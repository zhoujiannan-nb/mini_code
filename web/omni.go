package web

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ---------------------------------------------------------------------------
// Omni computer-use console.
//
// The console page (GET /omni) talks to a local computer-use engine
// (examples/plugins/computer-use/engine.py, listening on OMNI_ENGINE_URL,
// default http://127.0.0.1:9022). The engine:
//
//   * enumerates visible top-level windows on this desktop
//   * captures the chosen application window (PrintWindow / screen grab)
//   * asks the vision model (OpenAI-compatible /chat/completions, default the
//     gpu8 Qwen3.8-Flash-Next vLLM behind the 19007 tunnel) for ONE tiny JSON
//     control action
//   * executes it for real with SendInput / SetCursorPos / mouse_event
//
// All endpoints below are thin JSON proxies to that engine, so the browser
// page and the MiniCode plugin tools share exactly the same executor.
// ---------------------------------------------------------------------------

type omniConfig struct {
	EngineURL  string `json:"engine_url"`
	BaseURL    string `json:"base_url"`
	APIKey     string `json:"api_key"`
	Model      string `json:"model"`
	MaxTokens  int    `json:"max_tokens"`
	TimeoutSec int    `json:"timeout_sec"`
}

func omniDefaults() omniConfig {
	return omniConfig{
		EngineURL:  envOr("OMNI_ENGINE_URL", "http://127.0.0.1:9022"),
		BaseURL:    envOr("OMNI_BASE_URL", "http://127.0.0.1:19007/v1"),
		APIKey:     envOr("OMNI_API_KEY", "demo"),
		Model:      envOr("OMNI_MODEL", "qwen3.8-flash-next"),
		MaxTokens:  envInt("OMNI_MAX_TOKENS", 160),
		TimeoutSec: envInt("OMNI_TIMEOUT_SEC", 90),
	}
}

func envOr(k, d string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return d
}

func envInt(k string, d int) int {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return d
}

var (
	omniMu  sync.RWMutex
	omniCfg = omniDefaults()
)

func omniGetConfig() omniConfig {
	omniMu.RLock()
	defer omniMu.RUnlock()
	return omniCfg
}

func omniSetConfig(patch map[string]interface{}) omniConfig {
	omniMu.Lock()
	defer omniMu.Unlock()
	if v, ok := patch["engine_url"].(string); ok && strings.TrimSpace(v) != "" {
		omniCfg.EngineURL = strings.TrimRight(strings.TrimSpace(v), "/")
	}
	if v, ok := patch["base_url"].(string); ok && strings.TrimSpace(v) != "" {
		omniCfg.BaseURL = strings.TrimSpace(v)
	}
	if v, ok := patch["api_key"].(string); ok {
		omniCfg.APIKey = v
	}
	if v, ok := patch["model"].(string); ok && strings.TrimSpace(v) != "" {
		omniCfg.Model = strings.TrimSpace(v)
	}
	if v, ok := patch["max_tokens"].(float64); ok && v > 0 {
		omniCfg.MaxTokens = int(v)
	}
	if v, ok := patch["timeout_sec"].(float64); ok && v > 0 {
		omniCfg.TimeoutSec = int(v)
	}
	return omniCfg
}

// omniEngineCall forwards one JSON request to the local computer-use engine.
func omniEngineCall(method, path string, body []byte, timeout time.Duration) (int, []byte, error) {
	cfg := omniGetConfig()
	url := strings.TrimRight(cfg.EngineURL, "/") + path
	var rd io.Reader
	if len(body) > 0 {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, url, rd)
	if err != nil {
		return 0, nil, err
	}
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	hc := &http.Client{Timeout: timeout}
	resp, err := hc.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, raw, nil
}

func (s *server) omniProxyWithBody(w http.ResponseWriter, r *http.Request, method, path string, timeout time.Duration) {
	var body []byte
	if method == http.MethodPost || method == http.MethodPut {
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4*1024*1024))
		if err != nil {
			writeErr(w, http.StatusBadRequest, "invalid request body")
			return
		}
		body = raw
	}
	code, raw, err := omniEngineCall(method, path, body, timeout)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]interface{}{
			"ok": false, "error": "computer-use 引擎不可达: " + err.Error(),
			"engine_url": omniGetConfig().EngineURL,
		})
		return
	}
	if code == http.StatusConflict {
		writeJSON(w, http.StatusConflict, json.RawMessage(raw))
		return
	}
	if len(raw) == 0 {
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true})
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write(raw)
}

func (s *server) handleOmniConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPut || r.Method == http.MethodPost {
		var patch map[string]interface{}
		if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid request body")
			return
		}
		cfg := omniSetConfig(patch)
		// push the vision-model settings to the engine as well
		push := map[string]interface{}{
			"base_url": cfg.BaseURL, "api_key": cfg.APIKey, "model": cfg.Model,
			"max_tokens": cfg.MaxTokens, "timeout_sec": cfg.TimeoutSec,
		}
		if b, err := json.Marshal(push); err == nil {
			_, _, _ = omniEngineCall("POST", "/config", b, 5*time.Second)
		}
	}
	cfg := omniGetConfig()
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"engine_url":  cfg.EngineURL,
		"base_url":    cfg.BaseURL,
		"model":       cfg.Model,
		"max_tokens":  cfg.MaxTokens,
		"timeout_sec": cfg.TimeoutSec,
		"has_key":     cfg.APIKey != "",
	})
}

func (s *server) handleOmniStatus(w http.ResponseWriter, r *http.Request) {
	cfg := omniGetConfig()
	out := map[string]interface{}{
		"ok":          true,
		"engine_url":  cfg.EngineURL,
		"base_url":    cfg.BaseURL,
		"model":       cfg.Model,
		"max_tokens":  cfg.MaxTokens,
		"timeout_sec": cfg.TimeoutSec,
	}
	// engine health
	if code, raw, err := omniEngineCall("GET", "/health", nil, 4*time.Second); err != nil {
		out["engine"] = false
		out["engine_error"] = err.Error()
	} else {
		var h map[string]interface{}
		_ = json.Unmarshal(raw, &h)
		out["engine"] = code == http.StatusOK && h["ok"] == true
		out["engine_pid"] = h["pid"]
		out["target"] = h["target"]
	}
	// vision model reachability
	req, err := http.NewRequest("GET", strings.TrimRight(cfg.BaseURL, "/")+"/models", nil)
	if err == nil {
		if cfg.APIKey != "" {
			req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
		}
		hc := &http.Client{Timeout: 4 * time.Second}
		resp, err := hc.Do(req)
		if err != nil {
			out["reachable"] = false
			out["error"] = err.Error()
		} else {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			out["reachable"] = resp.StatusCode == http.StatusOK
			if resp.StatusCode != http.StatusOK {
				out["error"] = "models endpoint returned " + http.StatusText(resp.StatusCode)
			}
			var models struct {
				Data []struct {
					ID string `json:"id"`
				} `json:"data"`
			}
			if json.Unmarshal(body, &models) == nil {
				ids := make([]string, 0, len(models.Data))
				for _, d := range models.Data {
					ids = append(ids, d.ID)
				}
				out["models"] = ids
			}
		}
	} else {
		out["reachable"] = false
		out["error"] = err.Error()
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *server) handleOmniWindows(w http.ResponseWriter, r *http.Request) {
	s.omniProxyWithBody(w, r, "GET", "/windows", 8*time.Second)
}

func (s *server) handleOmniSelect(w http.ResponseWriter, r *http.Request) {
	s.omniProxyWithBody(w, r, "POST", "/select", 8*time.Second)
}

func (s *server) handleOmniShot(w http.ResponseWriter, r *http.Request) {
	s.omniProxyWithBody(w, r, "POST", "/shot", 15*time.Second)
}

func (s *server) handleOmniStep(w http.ResponseWriter, r *http.Request) {
	cfg := omniGetConfig()
	timeout := time.Duration(cfg.TimeoutSec+15) * time.Second
	s.omniProxyWithBody(w, r, "POST", "/step", timeout)
}

func (s *server) handleOmniRun(w http.ResponseWriter, r *http.Request) {
	s.omniProxyWithBody(w, r, "POST", "/run", 10*time.Second)
}

func (s *server) handleOmniStop(w http.ResponseWriter, r *http.Request) {
	s.omniProxyWithBody(w, r, "POST", "/stop", 8*time.Second)
}

func (s *server) handleOmniState(w http.ResponseWriter, r *http.Request) {
	s.omniProxyWithBody(w, r, "GET", "/state"+r.URL.RawQuery, 8*time.Second)
}

func (s *server) handleOmniPage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Write([]byte(omniPageHTML))
}

// ---------------------------------------------------------------------------
// Live video-stream agent proxy (/api/omni/live/*)
//
// The engine keeps an always-on 10fps window stream pushed to the gpu8
// vision sidecar.  The model is NOT called while idle: only a text instruction
// (/api/omni/live/task) triggers the perceive -> decide -> act loop.  When the
// task finishes (or before the first one) the engine keeps emitting a
// "waiting" heartbeat whose KV cache is evicted in fixed 16-token groups.
// ---------------------------------------------------------------------------

func (s *server) handleOmniLiveState(w http.ResponseWriter, r *http.Request) {
	s.omniProxyWithBody(w, r, "GET", "/live/state", 8*time.Second)
}

func (s *server) handleOmniLiveEvents(w http.ResponseWriter, r *http.Request) {
	path := "/live/events"
	if r.URL.RawQuery != "" {
		path += "?" + r.URL.RawQuery
	}
	s.omniProxyWithBody(w, r, "GET", path, 8*time.Second)
}

func (s *server) handleOmniLiveStart(w http.ResponseWriter, r *http.Request) {
	s.omniProxyWithBody(w, r, "POST", "/live/start", 20*time.Second)
}

func (s *server) handleOmniLiveTask(w http.ResponseWriter, r *http.Request) {
	s.omniProxyWithBody(w, r, "POST", "/live/task", 40*time.Second)
}

func (s *server) handleOmniLiveStop(w http.ResponseWriter, r *http.Request) {
	s.omniProxyWithBody(w, r, "POST", "/live/stop", 10*time.Second)
}

func (s *server) handleOmniLiveAbort(w http.ResponseWriter, r *http.Request) {
	s.omniProxyWithBody(w, r, "POST", "/live/abort", 8*time.Second)
}

func (s *server) handleOmniLiveBrowser(w http.ResponseWriter, r *http.Request) {
	s.omniProxyWithBody(w, r, "POST", "/live/browser", 45*time.Second)
}

func (s *server) handleOmniProcesses(w http.ResponseWriter, r *http.Request) {
	s.omniProxyWithBody(w, r, "GET", "/processes", 8*time.Second)
}

// handleOmniLiveFrame proxies the latest live JPEG frame (or, when the live
// stream is not started, a one-off screenshot of the target window) as binary
// image/jpeg so the client page can show the real-time view.
func (s *server) handleOmniLiveFrame(w http.ResponseWriter, r *http.Request) {
	// 1) the live stream's most recent frame (grid reference overlay already
	//    burned in by the engine)
	code, raw, err := omniEngineCall("GET", "/live/frame", nil, 6*time.Second)
	if err == nil && code == http.StatusOK && len(raw) > 0 {
		w.Header().Set("Content-Type", "image/jpeg")
		w.Header().Set("Cache-Control", "no-store")
		w.Write(raw)
		return
	}
	// 2) fall back to a fresh shot of the currently selected / target window
	cfg := omniGetConfig()
	timeout := 12 * time.Second
	code, raw, err = omniEngineCall("POST", "/shot", []byte(`{"max_side":1080}`), timeout)
	if err != nil || code != http.StatusOK || len(raw) == 0 {
		writeJSON(w, http.StatusBadGateway, map[string]interface{}{
			"ok": false, "error": "暂无实时画面（需先打开浏览器并启动视频流）",
			"engine_url": cfg.EngineURL,
		})
		return
	}
	var shot struct {
		OK      bool   `json:"ok"`
		DataURL string `json:"data_url"`
		Error   string `json:"error"`
	}
	if err := json.Unmarshal(raw, &shot); err != nil || !shot.OK || !strings.HasPrefix(shot.DataURL, "data:image/jpeg;base64,") {
		writeJSON(w, http.StatusBadGateway, map[string]interface{}{
			"ok": false, "error": "截屏失败: " + shot.Error,
			"engine_url": cfg.EngineURL,
		})
		return
	}
	img, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(shot.DataURL, "data:image/jpeg;base64,"))
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]interface{}{"ok": false, "error": "截屏解码失败"})
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(img)
}

// ---------------------------------------------------------------------------
// Session WebSocket agent (/api/omni/session/*).
//
// Unlike the legacy /live/* HTTP ask loop, this keeps one bidirectional
// WebSocket open between the local engine and the gpu8 sidecar.  JPEG frames
// flow continuously and are gated/encoded on the sidecar; the model is only
// called after a text task.  State is read from the local engine, which
// mirrors the sidecar's latest state snapshot.
// ---------------------------------------------------------------------------

func (s *server) handleOmniSessionState(w http.ResponseWriter, r *http.Request) {
	s.omniProxyWithBody(w, r, "GET", "/live/session/state", 8*time.Second)
}

func (s *server) handleOmniSessionStart(w http.ResponseWriter, r *http.Request) {
	s.omniProxyWithBody(w, r, "POST", "/live/session/start", 30*time.Second)
}

func (s *server) handleOmniSessionTask(w http.ResponseWriter, r *http.Request) {
	s.omniProxyWithBody(w, r, "POST", "/live/session/task", 15*time.Second)
}

func (s *server) handleOmniSessionAbort(w http.ResponseWriter, r *http.Request) {
	s.omniProxyWithBody(w, r, "POST", "/live/session/abort", 8*time.Second)
}

func (s *server) handleOmniSessionStop(w http.ResponseWriter, r *http.Request) {
	s.omniProxyWithBody(w, r, "POST", "/live/session/stop", 10*time.Second)
}

func (s *server) handleOmniSessionFrame(w http.ResponseWriter, r *http.Request) {
	code, raw, err := omniEngineCall("GET", "/live/session/frame", nil, 5*time.Second)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]interface{}{
			"ok": false, "error": "computer-use 引擎不可达: " + err.Error()})
		return
	}
	if code != http.StatusOK || len(raw) == 0 {
		writeJSON(w, http.StatusNotFound, map[string]interface{}{
			"ok": false, "error": "暂无会话画面，请先开始会话"})
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(raw)
}

// (the console page template lives in omni_page.go)
