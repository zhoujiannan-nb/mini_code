package web

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestParseControlJSON(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"plain click", `{"action":"click","x":100,"y":200}`, "click"},
		{"fenced", "```json\n{\"action\":\"type\",\"text\":\"hello\"}\n```", "type"},
		{"prose around", `好的，下一步：{"action":"scroll","x":10,"y":20,"dy":-3} 结束`, "scroll"},
		{"done", `{"action":"done","summary":"ok"}`, "done"},
		{"no json", "我不知道该做什么", ""},
		{"not an action", `{"foo":1}`, ""},
		{"broken", `{"action":"click",`, ""},
	}
	for _, c := range cases {
		act := parseControlJSON(c.in)
		got := ""
		if act != nil {
			got = act.Action
		}
		if got != c.want {
			t.Errorf("%s: parseControlJSON(%q).action = %q, want %q", c.name, c.in, got, c.want)
		}
	}
	if act := parseControlJSON(`{"action":"click","x":12,"y":34}`); act == nil || act.X == nil || *act.X != 12 || *act.Y != 34 {
		t.Errorf("coordinates not parsed: %+v", act)
	}
}

func TestOmniFrameForwardsImageAndParsesAction(t *testing.T) {
	var gotBody map[string]interface{}
	var gotAuth string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"content":"{\"action\":\"click\",\"x\":50,\"y\":60}"}}],"usage":{"prompt_tokens":10}}`)
	}))
	defer upstream.Close()

	omniSetConfig(map[string]interface{}{"base_url": upstream.URL + "/v1", "api_key": "k-test", "model": "vis-model"})
	t.Cleanup(func() {
		d := omniDefaults()
		omniSetConfig(map[string]interface{}{"base_url": d.BaseURL, "api_key": d.APIKey, "model": d.Model})
	})

	be := newTestBackend(t)
	api := httptest.NewServer(NewServer(be))
	defer api.Close()

	dataURL := "data:image/jpeg;base64," + strings.Repeat("A", 100)
	reqBody, _ := json.Marshal(map[string]interface{}{
		"mode": "screen", "image": dataURL, "prompt": "点击登录按钮", "width": 1024, "height": 600,
	})
	resp, err := http.Post(api.URL+"/api/omni/frame", "application/json", strings.NewReader(string(reqBody)))
	if err != nil {
		t.Fatalf("POST /api/omni/frame: %v", err)
	}
	defer resp.Body.Close()
	var out omniFrameResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !out.OK {
		t.Fatalf("expected ok, got error %q", out.Error)
	}
	if out.Action == nil || out.Action.Action != "click" || out.Action.X == nil || *out.Action.X != 50 {
		t.Fatalf("action not parsed: %+v", out.Action)
	}
	if gotAuth != "Bearer k-test" {
		t.Errorf("upstream auth = %q, want Bearer k-test", gotAuth)
	}
	if gotBody["model"] != "vis-model" {
		t.Errorf("upstream model = %v, want vis-model", gotBody["model"])
	}
	msgs, _ := gotBody["messages"].([]interface{})
	if len(msgs) != 2 {
		t.Fatalf("expected system+user messages, got %d", len(msgs))
	}
	last := msgs[1].(map[string]interface{})
	parts, _ := last["content"].([]interface{})
	if len(parts) != 2 {
		t.Fatalf("expected text+image_url parts, got %d", len(parts))
	}
	p1 := parts[1].(map[string]interface{})
	if p1["type"] != "image_url" {
		t.Errorf("part[1].type = %v, want image_url", p1["type"])
	}
	img := p1["image_url"].(map[string]interface{})
	if img["url"] != dataURL {
		t.Errorf("image_url.url not forwarded verbatim")
	}
}

func TestOmniFrameCameraModeNoAction(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"choices":[{"message":{"content":"桌上有一杯咖啡和一台笔记本电脑。"}}]}`)
	}))
	defer upstream.Close()
	omniSetConfig(map[string]interface{}{"base_url": upstream.URL + "/v1", "model": "vis-model"})
	t.Cleanup(func() {
		d := omniDefaults()
		omniSetConfig(map[string]interface{}{"base_url": d.BaseURL, "model": d.Model})
	})

	be := newTestBackend(t)
	api := httptest.NewServer(NewServer(be))
	defer api.Close()

	dataURL := "data:image/jpeg;base64," + strings.Repeat("B", 100)
	reqBody, _ := json.Marshal(map[string]interface{}{"mode": "camera", "image": dataURL, "width": 512, "height": 384})
	resp, err := http.Post(api.URL+"/api/omni/frame", "application/json", strings.NewReader(string(reqBody)))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	var out omniFrameResponse
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if !out.OK || out.Answer == "" {
		t.Fatalf("unexpected response: %+v", out)
	}
	if out.Action != nil {
		t.Errorf("camera mode must not produce an action, got %+v", out.Action)
	}
}

func TestOmniFrameValidation(t *testing.T) {
	be := newTestBackend(t)
	api := httptest.NewServer(NewServer(be))
	defer api.Close()

	for _, body := range []string{
		`{"mode":"camera","image":"not-a-data-url"}`,
		`{"mode":"bogus","image":"data:image/jpeg;base64,` + strings.Repeat("A", 100) + `"}`,
		`not json`,
	} {
		resp, err := http.Post(api.URL+"/api/omni/frame", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatalf("POST: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("body %q: status = %d, want 400", body, resp.StatusCode)
		}
	}
}

func TestOmniControlExecuteDemoPad(t *testing.T) {
	be := newTestBackend(t)
	api := httptest.NewServer(NewServer(be))
	defer api.Close()

	post := func(body string) map[string]interface{} {
		resp, err := http.Post(api.URL+"/api/omni/control/execute", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatalf("POST execute %s: %v", body, err)
		}
		defer resp.Body.Close()
		var out map[string]interface{}
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return out
	}

	// click is executed against the in-page demo pad and becomes the typing target
	out := post(`{"action":"click","x":10,"y":20}`)
	if out["executed"] != true || out["scope"] != "omni_demo_pad" {
		t.Errorf("click should execute in the demo pad, got %+v", out)
	}
	if out["describe"] != "click at (10,20)" {
		t.Errorf("describe = %v", out["describe"])
	}
	tgt, _ := out["target"].(map[string]interface{})
	if tgt == nil || tgt["x"] != float64(10) || tgt["y"] != float64(20) {
		t.Errorf("target = %+v", out["target"])
	}

	// a following type reports the last click as its target
	ty := post(`{"action":"type","text":"hello omni"}`)
	if ty["executed"] != true || ty["text"] != "hello omni" {
		t.Errorf("type should execute in demo pad, got %+v", ty)
	}
	if tt, _ := ty["target"].(map[string]interface{}); tt == nil || tt["x"] != float64(10) {
		t.Errorf("type target did not follow click: %+v", ty["target"])
	}

	// click without coordinates is rejected
	bad := post(`{"action":"click"}`)
	if bad["executed"] != false || bad["error"] == nil {
		t.Errorf("click without x/y must be rejected, got %+v", bad)
	}
	// empty text is rejected
	if r := post(`{"action":"type","text":"  "}`); r["executed"] != false {
		t.Errorf("empty type must be rejected, got %+v", r)
	}
	// key is recorded
	if k := post(`{"action":"key","key":"Enter"}`); k["executed"] != true || k["key"] != "Enter" {
		t.Errorf("key should be accepted, got %+v", k)
	}
	// scroll/wait/done are acknowledged but not executed
	if s := post(`{"action":"scroll","x":1,"y":2,"dy":-3}`); s["executed"] != false || s["ack"] != true {
		t.Errorf("scroll should only be acknowledged, got %+v", s)
	}
	// unknown actions are rejected and can never touch the OS
	if u := post(`{"action":"format_disk"}`); u["executed"] != false || u["error"] == nil {
		t.Errorf("unsupported action must be rejected, got %+v", u)
	}
}

func TestOmniPageAndStatus(t *testing.T) {
	be := newTestBackend(t)
	api := httptest.NewServer(NewServer(be))
	defer api.Close()

	resp, err := http.Get(api.URL + "/omni")
	if err != nil {
		t.Fatalf("GET /omni: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "getUserMedia") || !strings.Contains(string(body), "getDisplayMedia") {
		t.Errorf("omni page missing media capture calls (status %d, %d bytes)", resp.StatusCode, len(body))
	}

	// point at a dead upstream so the probe returns quickly
	omniSetConfig(map[string]interface{}{"base_url": "http://127.0.0.1:1/v1"})
	t.Cleanup(func() {
		d := omniDefaults()
		omniSetConfig(map[string]interface{}{"base_url": d.BaseURL})
	})
	st, err := http.Get(api.URL + "/api/omni/status")
	if err != nil {
		t.Fatalf("GET status: %v", err)
	}
	defer st.Body.Close()
	var out map[string]interface{}
	_ = json.NewDecoder(st.Body).Decode(&out)
	if out["reachable"] != false {
		t.Errorf("dead upstream should be unreachable, got %+v", out)
	}
}
