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

// fakeEngine starts an httptest server that mimics the computer-use engine's
// JSON endpoints and records the last request it received.
func fakeEngine(t *testing.T) (*httptest.Server, *map[string]interface{}, *string) {
	t.Helper()
	last := map[string]interface{}{}
	lastPath := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastPath = r.Method + " " + r.URL.Path
		body, _ := io.ReadAll(r.Body)
		if len(body) > 0 {
			_ = json.Unmarshal(body, &last)
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/health":
			fmt.Fprint(w, `{"ok":true,"service":"computer-use","pid":1234,"target":null}`)
		case "/windows":
			fmt.Fprint(w, `{"ok":true,"windows":[{"hwnd":111,"title":"CU Test App","proc":"python.exe","rect":[10,20,610,420],"w":600,"h":400},{"hwnd":222,"title":"浏览器","proc":"chrome.exe","rect":[0,0,1280,800],"w":1280,"h":800}]}`)
		case "/select":
			fmt.Fprint(w, `{"ok":true,"window":{"hwnd":111,"title":"CU Test App","proc":"python.exe","rect":[10,20,610,420],"w":600,"h":400}}`)
		case "/shot":
			fmt.Fprint(w, `{"ok":true,"data_url":"data:image/jpeg;base64,AAAA","frame_w":600,"frame_h":400,"win_w":600,"win_h":400,"rect":[10,20,610,420],"backend":"printwindow","capture_ms":42,"window":{"hwnd":111,"title":"CU Test App"}}`)
		case "/step":
			fmt.Fprint(w, `{"ok":true,"answer":"{\"action\":\"click\",\"x\":50,\"y\":60}","action":{"action":"click","x":50,"y":60},"executed":true,"exec":{"executed":true,"describe":"click at (50,60)","target":{"x":50,"y":60}},"model_ms":500,"capture_ms":40,"latency_ms":560,"image":"data:image/jpeg;base64,AAAA","frame_w":600,"frame_h":400,"window":{"hwnd":111,"title":"CU Test App"}}`)
		case "/run":
			fmt.Fprint(w, `{"ok":true,"started":true}`)
		case "/stop":
			fmt.Fprint(w, `{"ok":true,"stopping":true}`)
		case "/state":
			fmt.Fprint(w, `{"ok":true,"running":false,"steps":[{"action":{"action":"done","summary":"ok"},"executed":true,"exec":{"executed":true,"describe":"done: ok"}}],"result":{"done":true,"final":"ok"},"target":{"hwnd":111,"title":"CU Test App"}}`)
		case "/config":
			fmt.Fprint(w, `{"ok":true}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &last, &lastPath
}

func withEngine(t *testing.T, url string) {
	t.Helper()
	omniSetConfig(map[string]interface{}{"engine_url": url})
	t.Cleanup(func() {
		d := omniDefaults()
		omniSetConfig(map[string]interface{}{"engine_url": d.EngineURL, "base_url": d.BaseURL, "model": d.Model, "api_key": d.APIKey})
	})
}

func TestOmniStatusReportsEngineAndModel(t *testing.T) {
	eng, _, _ := fakeEngine(t)
	withEngine(t, eng.URL)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":[{"id":"qwen3.8-flash-next"}]}`)
	}))
	defer upstream.Close()
	omniSetConfig(map[string]interface{}{"base_url": upstream.URL + "/v1"})

	be := newTestBackend(t)
	api := httptest.NewServer(NewServer(be))
	defer api.Close()

	resp, err := http.Get(api.URL + "/api/omni/status")
	if err != nil {
		t.Fatalf("GET status: %v", err)
	}
	defer resp.Body.Close()
	var out map[string]interface{}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if out["engine"] != true {
		t.Errorf("engine should be reachable, got %+v", out)
	}
	if out["reachable"] != true {
		t.Errorf("vision model should be reachable, got %+v", out)
	}
	if out["engine_pid"] != float64(1234) {
		t.Errorf("engine_pid = %v", out["engine_pid"])
	}
}

func TestOmniStatusDeadEngine(t *testing.T) {
	withEngine(t, "http://127.0.0.1:1")
	omniSetConfig(map[string]interface{}{"base_url": "http://127.0.0.1:1/v1"})
	be := newTestBackend(t)
	api := httptest.NewServer(NewServer(be))
	defer api.Close()

	resp, err := http.Get(api.URL + "/api/omni/status")
	if err != nil {
		t.Fatalf("GET status: %v", err)
	}
	defer resp.Body.Close()
	var out map[string]interface{}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if out["engine"] != false || out["engine_error"] == nil {
		t.Errorf("dead engine should be reported, got %+v", out)
	}
	if out["reachable"] != false {
		t.Errorf("dead model should be unreachable, got %+v", out)
	}
}

func TestOmniWindowsProxy(t *testing.T) {
	eng, _, _ := fakeEngine(t)
	withEngine(t, eng.URL)
	be := newTestBackend(t)
	api := httptest.NewServer(NewServer(be))
	defer api.Close()

	resp, err := http.Get(api.URL + "/api/omni/windows")
	if err != nil {
		t.Fatalf("GET windows: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || !strings.Contains(string(body), "CU Test App") || !strings.Contains(string(body), "浏览器") {
		t.Errorf("windows proxy wrong: status %d body %s", resp.StatusCode, body)
	}
}

func TestOmniSelectShotStepRunStop(t *testing.T) {
	eng, last, lastPath := fakeEngine(t)
	withEngine(t, eng.URL)
	be := newTestBackend(t)
	api := httptest.NewServer(NewServer(be))
	defer api.Close()

	post := func(path, body string) (int, map[string]interface{}) {
		resp, err := http.Post(api.URL+path, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatalf("POST %s: %v", path, err)
		}
		defer resp.Body.Close()
		var out map[string]interface{}
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	// select forwards the hwnd/maximize payload verbatim
	code, out := post("/api/omni/select", `{"hwnd":111,"maximize":true}`)
	if code != 200 || out["ok"] != true {
		t.Fatalf("select: code=%d out=%+v", code, out)
	}
	if *lastPath != "POST /select" || (*last)["hwnd"] != float64(111) || (*last)["maximize"] != true {
		t.Errorf("select payload not forwarded: %s %+v", *lastPath, *last)
	}

	// shot
	code, out = post("/api/omni/shot", `{"max_side":1024}`)
	if code != 200 || out["frame_w"] != float64(600) {
		t.Fatalf("shot: code=%d out=%+v", code, out)
	}
	if (*last)["max_side"] != float64(1024) {
		t.Errorf("shot payload not forwarded: %+v", *last)
	}

	// step returns the parsed action and execution result
	code, out = post("/api/omni/step", `{"prompt":"点击按钮","execute":true}`)
	if code != 200 || out["executed"] != true {
		t.Fatalf("step: code=%d out=%+v", code, out)
	}
	if (*last)["prompt"] != "点击按钮" || (*last)["execute"] != true {
		t.Errorf("step payload not forwarded: %+v", *last)
	}
	act, _ := out["action"].(map[string]interface{})
	if act == nil || act["action"] != "click" || act["x"] != float64(50) {
		t.Errorf("step action = %+v", out["action"])
	}

	// run
	code, out = post("/api/omni/run", `{"goal":"做点什么","max_steps":5,"execute":true}`)
	if code != 200 || out["started"] != true {
		t.Fatalf("run: code=%d out=%+v", code, out)
	}
	if (*last)["goal"] != "做点什么" || (*last)["max_steps"] != float64(5) {
		t.Errorf("run payload not forwarded: %+v", *last)
	}

	// state (GET)
	resp, err := http.Get(api.URL + "/api/omni/state")
	if err != nil {
		t.Fatalf("GET state: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("state status = %d", resp.StatusCode)
	}

	// stop
	code, out = post("/api/omni/stop", `{}`)
	if code != 200 || out["stopping"] != true {
		t.Errorf("stop: code=%d out=%+v", code, out)
	}
}

func TestOmniProxyEngineDown(t *testing.T) {
	withEngine(t, "http://127.0.0.1:1")
	be := newTestBackend(t)
	api := httptest.NewServer(NewServer(be))
	defer api.Close()

	resp, err := http.Post(api.URL+"/api/omni/step", "application/json", strings.NewReader(`{"prompt":"x"}`))
	if err != nil {
		t.Fatalf("POST step: %v", err)
	}
	defer resp.Body.Close()
	var out map[string]interface{}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if resp.StatusCode != http.StatusBadGateway || out["ok"] != false || out["error"] == nil {
		t.Errorf("engine-down proxy: status=%d out=%+v", resp.StatusCode, out)
	}
}

func TestOmniConfigPushesToEngine(t *testing.T) {
	eng, last, lastPath := fakeEngine(t)
	withEngine(t, eng.URL)
	be := newTestBackend(t)
	api := httptest.NewServer(NewServer(be))
	defer api.Close()

	req, _ := http.NewRequest(http.MethodPut, api.URL+"/api/omni/config",
		strings.NewReader(`{"model":"vis-model","max_tokens":200}`))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("PUT config: %v", err)
	}
	defer resp.Body.Close()
	var out map[string]interface{}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if out["model"] != "vis-model" || out["max_tokens"] != float64(200) {
		t.Errorf("config response = %+v", out)
	}
	if *lastPath != "POST /config" || (*last)["model"] != "vis-model" || (*last)["max_tokens"] != float64(200) {
		t.Errorf("config not pushed to engine: %s %+v", *lastPath, *last)
	}
}

func TestOmniPageHasNoCamera(t *testing.T) {
	be := newTestBackend(t)
	api := httptest.NewServer(NewServer(be))
	defer api.Close()

	resp, err := http.Get(api.URL + "/omni")
	if err != nil {
		t.Fatalf("GET /omni: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	html := string(body)
	if resp.StatusCode != 200 {
		t.Fatalf("GET /omni status = %d", resp.StatusCode)
	}
	// the camera capture module is gone for good
	for _, forbidden := range []string{"getUserMedia", "打开摄像头", "摄像头"} {
		if strings.Contains(html, forbidden) {
			t.Errorf("/omni page still mentions camera (%q)", forbidden)
		}
	}
	// computer-use console essentials
	for _, want := range []string{
		"Computer Use", "/api/omni/windows", "/api/omni/select", "/api/omni/shot",
		"/api/omni/step", "/api/omni/run", "/api/omni/stop", "/api/omni/state", "SendInput",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("/omni page missing %q", want)
		}
	}
}
