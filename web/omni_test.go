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
		case "/live/state":
			fmt.Fprint(w, `{"ok":true,"stream":{"ready":true,"window":{"hwnd":222,"title":"知乎 - Chrome"},"frame":[649,1080],"fps":9.8,"captured":92,"pushed":80,"grid":true,"encode":{"encoded":31}},"agent":{"running":false,"phase":"待命","steps":[]},"waiting":{"active":true,"interval_s":2,"group_size":16,"ticks":3,"kept_tokens":16,"dropped_groups":2,"dropped_tokens":32,"last":{"seq":3,"signal":"waiting","cache":{"group_size":16,"dropped":16}}}}`)
		case "/live/events":
			fmt.Fprint(w, `{"ok":true,"events":[{"seq":1,"kind":"task","text":"开始指令: 打开知乎"}],"last_seq":1}`)
		case "/live/start":
			fmt.Fprint(w, `{"ok":true,"window":{"hwnd":222,"title":"知乎 - Chrome"},"pushed":12}`)
		case "/live/task":
			fmt.Fprint(w, `{"ok":true,"started":true,"instruction":"打开知乎刷一下"}`)
		case "/live/stop":
			fmt.Fprint(w, `{"ok":true,"stopped":true}`)
		case "/live/abort":
			fmt.Fprint(w, `{"ok":true,"aborting":true}`)
		case "/live/browser":
			fmt.Fprint(w, `{"ok":true,"reused":true,"window":{"hwnd":222,"title":"知乎 - Chrome"}}`)
		case "/processes":
			fmt.Fprint(w, `{"ok":true,"count":2,"processes":[{"pid":4,"name":"chrome.exe","mem_mb":512.5},{"pid":9,"name":"python.exe","mem_mb":33.1}]}`)
		case "/live/frame":
			w.Header().Set("Content-Type", "image/jpeg")
			w.Write([]byte{0xFF, 0xD8, 0xFF, 0xD9})
		case "/live/session/state":
			fmt.Fprint(w, `{"ok":true,"active":true,"session_id":"test-session","link":{"connected":true},"stream":{"ready":true,"fps":9.9,"window":{"title":"整个桌面"},"frame":[1000,600],"captured":10,"pushed":9},"remote":{"task":{"id":1,"active":false,"busy":false},"stream":{"keyframe":{"encoded":3}},"latest":null,"stats":{},"steps":[],"events":[]},"local_events":[],"last_error":""}`)
		case "/live/session/start":
			fmt.Fprint(w, `{"ok":true,"session_id":"test-session","link":true}`)
		case "/live/session/task":
			fmt.Fprint(w, `{"ok":true,"sent":true}`)
		case "/live/session/abort":
			fmt.Fprint(w, `{"ok":true,"aborting":true}`)
		case "/live/session/stop":
			fmt.Fprint(w, `{"ok":true,"stopped":true}`)
		case "/live/session/frame":
			w.Header().Set("Content-Type", "image/jpeg")
			w.Write([]byte{0xFF, 0xD8, 0xFF, 0xD9})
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
	// session screen-control agent console essentials
	for _, want := range []string{
		"屏幕控制会话", "/api/omni/session/state", "/api/omni/session/frame",
		"/api/omni/session/start", "/api/omni/session/task",
		"/api/omni/session/abort", "/api/omni/session/stop",
		"/api/omni/windows", "整个桌面", "历史", "低清", "发送指令",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("/omni page missing %q", want)
		}
	}
	for _, forbidden := range []string{"等待信号", "16 tokens"} {
		if strings.Contains(html, forbidden) {
			t.Errorf("/omni page still mentions removed fake waiting cache (%q)", forbidden)
		}
	}
}

func TestOmniLiveStateAndEventsProxy(t *testing.T) {
	eng, _, lastPath := fakeEngine(t)
	withEngine(t, eng.URL)
	be := newTestBackend(t)
	api := httptest.NewServer(NewServer(be))
	defer api.Close()

	resp, err := http.Get(api.URL + "/api/omni/live/state")
	if err != nil {
		t.Fatalf("GET live state: %v", err)
	}
	defer resp.Body.Close()
	var out map[string]interface{}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if *lastPath != "GET /live/state" || out["ok"] != true {
		t.Fatalf("live state proxy: %s %+v", *lastPath, out)
	}
	stream, _ := out["stream"].(map[string]interface{})
	if stream == nil || stream["ready"] != true || stream["grid"] != true {
		t.Errorf("stream state = %+v", out["stream"])
	}
	waiting, _ := out["waiting"].(map[string]interface{})
	if waiting == nil || waiting["group_size"] != float64(16) || waiting["dropped_tokens"] != float64(32) {
		t.Errorf("waiting heartbeat = %+v", out["waiting"])
	}
	agent, _ := out["agent"].(map[string]interface{})
	if agent == nil || agent["running"] != false || agent["phase"] != "待命" {
		t.Errorf("agent state = %+v", out["agent"])
	}

	resp2, err := http.Get(api.URL + "/api/omni/live/events?since=0")
	if err != nil {
		t.Fatalf("GET live events: %v", err)
	}
	defer resp2.Body.Close()
	var ev map[string]interface{}
	_ = json.NewDecoder(resp2.Body).Decode(&ev)
	if ev["ok"] != true {
		t.Errorf("live events = %+v", ev)
	}
	evs, _ := ev["events"].([]interface{})
	if len(evs) != 1 {
		t.Errorf("events = %+v", ev["events"])
	}
}

func TestOmniLiveTaskStartStopAbortBrowser(t *testing.T) {
	eng, last, lastPath := fakeEngine(t)
	withEngine(t, eng.URL)
	be := newTestBackend(t)
	api := httptest.NewServer(NewServer(be))
	defer api.Close()

	post := func(path, body string) map[string]interface{} {
		resp, err := http.Post(api.URL+path, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatalf("POST %s: %v", path, err)
		}
		defer resp.Body.Close()
		var out map[string]interface{}
		_ = json.NewDecoder(resp.Body).Decode(&out)
		if resp.StatusCode != 200 {
			t.Errorf("POST %s status=%d", path, resp.StatusCode)
		}
		return out
	}

	if out := post("/api/omni/live/start", `{}`); out["ok"] != true || *lastPath != "POST /live/start" {
		t.Errorf("live start: %s %+v", *lastPath, out)
	}
	if out := post("/api/omni/live/task", `{"instruction":"打开知乎刷一下，点赞2个"}`); out["started"] != true || (*last)["instruction"] != "打开知乎刷一下，点赞2个" {
		t.Errorf("live task: %s %+v", *lastPath, out)
	}
	if out := post("/api/omni/live/stop", `{}`); out["stopped"] != true || *lastPath != "POST /live/stop" {
		t.Errorf("live stop: %s %+v", *lastPath, out)
	}
	if out := post("/api/omni/live/abort", `{}`); out["aborting"] != true || *lastPath != "POST /live/abort" {
		t.Errorf("live abort: %s %+v", *lastPath, out)
	}
	if out := post("/api/omni/live/browser", `{"url":"https://www.zhihu.com/"}`); out["ok"] != true || (*last)["url"] != "https://www.zhihu.com/" {
		t.Errorf("live browser: %s %+v", *lastPath, out)
	}
}

func TestOmniLiveFrameAndProcesses(t *testing.T) {
	eng, _, lastPath := fakeEngine(t)
	withEngine(t, eng.URL)
	be := newTestBackend(t)
	api := httptest.NewServer(NewServer(be))
	defer api.Close()

	resp, err := http.Get(api.URL + "/api/omni/live/frame")
	if err != nil {
		t.Fatalf("GET live frame: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "image/jpeg" || len(body) < 4 {
		t.Errorf("live frame: status=%d ct=%q len=%d path=%s", resp.StatusCode, resp.Header.Get("Content-Type"), len(body), *lastPath)
	}

	resp2, err := http.Get(api.URL + "/api/omni/processes?limit=10")
	if err != nil {
		t.Fatalf("GET processes: %v", err)
	}
	defer resp2.Body.Close()
	var out map[string]interface{}
	_ = json.NewDecoder(resp2.Body).Decode(&out)
	if out["ok"] != true || *lastPath != "GET /processes" {
		t.Errorf("processes: %s %+v", *lastPath, out)
	}
	procs, _ := out["processes"].([]interface{})
	if len(procs) != 2 {
		t.Errorf("processes = %+v", out["processes"])
	}
}

func TestOmniSessionProxy(t *testing.T) {
	eng, last, lastPath := fakeEngine(t)
	withEngine(t, eng.URL)
	be := newTestBackend(t)
	api := httptest.NewServer(NewServer(be))
	defer api.Close()

	resp, err := http.Get(api.URL + "/api/omni/session/state")
	if err != nil {
		t.Fatalf("GET session state: %v", err)
	}
	var state map[string]interface{}
	_ = json.NewDecoder(resp.Body).Decode(&state)
	resp.Body.Close()
	if *lastPath != "GET /live/session/state" || state["active"] != true {
		t.Fatalf("session state proxy: %s %+v", *lastPath, state)
	}

	post := func(path, body string) map[string]interface{} {
		r, err := http.Post(api.URL+path, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatalf("POST %s: %v", path, err)
		}
		defer r.Body.Close()
		var out map[string]interface{}
		_ = json.NewDecoder(r.Body).Decode(&out)
		return out
	}
	if out := post("/api/omni/session/start", `{"hwnd":222}`); out["ok"] != true || (*last)["hwnd"] != float64(222) || *lastPath != "POST /live/session/start" {
		t.Errorf("session start: %s %+v", *lastPath, out)
	}
	if out := post("/api/omni/session/task", `{"instruction":"帮我打开网页"}`); out["ok"] != true || (*last)["instruction"] != "帮我打开网页" || *lastPath != "POST /live/session/task" {
		t.Errorf("session task: %s %+v", *lastPath, out)
	}
	if out := post("/api/omni/session/abort", `{}`); out["ok"] != true || out["aborting"] != true || *lastPath != "POST /live/session/abort" {
		t.Errorf("session abort: %s %+v", *lastPath, out)
	}
	if out := post("/api/omni/session/stop", `{}`); out["ok"] != true || out["stopped"] != true || *lastPath != "POST /live/session/stop" {
		t.Errorf("session stop: %s %+v", *lastPath, out)
	}

	fr, err := http.Get(api.URL + "/api/omni/session/frame")
	if err != nil {
		t.Fatalf("GET session frame: %v", err)
	}
	defer fr.Body.Close()
	body, _ := io.ReadAll(fr.Body)
	if fr.StatusCode != 200 || fr.Header.Get("Content-Type") != "image/jpeg" || len(body) != 4 {
		t.Errorf("session frame: status=%d ct=%q len=%d", fr.StatusCode, fr.Header.Get("Content-Type"), len(body))
	}
}
