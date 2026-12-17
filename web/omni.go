package web

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ---------------------------------------------------------------------------
// Omni (video-in) demo endpoints.
//
// The browser captures a laptop camera or the shared screen (getUserMedia /
// getDisplayMedia) and POSTs one downscaled JPEG frame at a time to
// POST /api/omni/frame. The server forwards that frame to a vision-capable
// OpenAI-compatible endpoint using the normal image_url content part, and:
//
//   mode=camera     -> short Chinese description of what the camera sees (即拍即述)
//   mode=screen     -> a tiny JSON control action for driving the PC
//                      ({"action":"click","x":..,"y":..} / {"action":"type","text":"..."} / ...)
//
// The control JSON is only *parsed* here; executing it is a separate explicit
// opt-in call to POST /api/omni/control/execute (never automatic).
// ---------------------------------------------------------------------------

type omniConfig struct {
	BaseURL     string  `json:"base_url"`
	APIKey      string  `json:"api_key"`
	Model       string  `json:"model"`
	MaxTokens   int     `json:"max_tokens"`
	Temperature float64 `json:"temperature"`
	TimeoutSec  int     `json:"timeout_sec"`
}

func omniDefaults() omniConfig {
	return omniConfig{
		BaseURL:     envOr("OMNI_BASE_URL", "http://127.0.0.1:19007/v1"),
		APIKey:      envOr("OMNI_API_KEY", "demo"),
		Model:       envOr("OMNI_MODEL", "qwen3.8-flash-next"),
		MaxTokens:   envInt("OMNI_MAX_TOKENS", 160),
		Temperature: 0,
		TimeoutSec:  envInt("OMNI_TIMEOUT_SEC", 90),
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

func itoa(n int) string { return strconv.Itoa(n) }

var (
	omniMu   sync.RWMutex
	omniCfg  = omniDefaults()
	omniHTTP = &http.Client{Timeout: 120 * time.Second}
)

func omniGetConfig() omniConfig {
	omniMu.RLock()
	defer omniMu.RUnlock()
	return omniCfg
}

func omniSetConfig(patch map[string]interface{}) omniConfig {
	omniMu.Lock()
	defer omniMu.Unlock()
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

const omniCameraSystem = "你是实时视觉观察助手。用户给出一张笔记本电脑摄像头刚拍到的画面，" +
	"请立刻用一到两句简短中文描述你看到的主要内容（人物/物品/动作/场景），不要猜测看不到的东西。"

const omniScreenSystem = "你是一个电脑操作 Agent 的视觉前端。用户给出当前屏幕截图，以及一条操作指令（可能为空）。" +
	"请只输出一个极简的 JSON 控制字段，不要输出任何其他文字、markdown 或解释。必须严格符合下列格式之一：\n" +
	`{"action":"click","x":整数,"y":整数}  屏幕坐标(像素，左上角为0,0)点击` + "\n" +
	`{"action":"double_click","x":整数,"y":整数}` + "\n" +
	`{"action":"right_click","x":整数,"y":整数}` + "\n" +
	`{"action":"type","text":"要输入的文本"}` + "\n" +
	`{"action":"key","key":"Enter"}` + "  按键，如 Enter/Tab/Esc/Ctrl+C\n" +
	`{"action":"scroll","x":整数,"y":整数,"dy":整数}` + "  dy>0向下滚\n" +
	`{"action":"wait"}` + "  不确定时等待\n" +
	`{"action":"done","summary":"一句话说明已完成"}` + "\n" +
	"坐标必须落在截图分辨率范围内（用户消息里会给出截图宽高）。只输出一个 JSON 对象。"

func (s *server) handleOmniConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPut || r.Method == http.MethodPost {
		var patch map[string]interface{}
		if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid request body")
			return
		}
		omniSetConfig(patch)
	}
	cfg := omniGetConfig()
	writeJSON(w, http.StatusOK, map[string]interface{}{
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
		"base_url":    cfg.BaseURL,
		"model":       cfg.Model,
		"max_tokens":  cfg.MaxTokens,
		"timeout_sec": cfg.TimeoutSec,
	}
	// quick reachability probe (best effort, short timeout)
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

type omniFrameRequest struct {
	Mode      string     `json:"mode"`   // "camera" | "screen"
	Image     string     `json:"image"`  // data:image/jpeg;base64,...
	Prompt    string     `json:"prompt"` // optional instruction (screen mode)
	Width     int        `json:"width"`
	Height    int        `json:"height"`
	MaxTokens int        `json:"max_tokens"`
	History   []omniTurn `json:"history,omitempty"`
}

type omniTurn struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type omniControlAction struct {
	Action  string `json:"action"`
	X       *int   `json:"x,omitempty"`
	Y       *int   `json:"y,omitempty"`
	Dy      *int   `json:"dy,omitempty"`
	Text    string `json:"text,omitempty"`
	Key     string `json:"key,omitempty"`
	Summary string `json:"summary,omitempty"`
}

type omniFrameResponse struct {
	OK        bool               `json:"ok"`
	Mode      string             `json:"mode"`
	Answer    string             `json:"answer"`
	Action    *omniControlAction `json:"action,omitempty"`
	LatencyMs int64              `json:"latency_ms"`
	Model     string             `json:"model"`
	Tokens    map[string]any     `json:"tokens,omitempty"`
	Error     string             `json:"error,omitempty"`
}

func validateDataURLImage(s string) bool {
	if !strings.HasPrefix(s, "data:image/") {
		return false
	}
	return strings.Contains(s, ";base64,") && len(s) > 64 && len(s) <= 12*1024*1024
}

func parseControlJSON(text string) *omniControlAction {
	t := strings.TrimSpace(text)
	// strip ```json fences if the model added them despite instructions
	if strings.HasPrefix(t, "```") {
		if i := strings.Index(t, "\n"); i >= 0 {
			t = t[i+1:]
		}
		if j := strings.LastIndex(t, "```"); j >= 0 {
			t = t[:j]
		}
		t = strings.TrimSpace(t)
	}
	// find the first balanced {...} object in the text
	start := strings.Index(t, "{")
	if start < 0 {
		return nil
	}
	depth := 0
	inStr := false
	esc := false
	var buf strings.Builder
	for i := start; i < len(t); i++ {
		c := t[i]
		buf.WriteByte(c)
		if inStr {
			if esc {
				esc = false
			} else if c == '\\' {
				esc = true
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				var act omniControlAction
				if err := json.Unmarshal([]byte(buf.String()), &act); err != nil {
					return nil
				}
				act.Action = strings.TrimSpace(act.Action)
				if act.Action == "" {
					return nil
				}
				return &act
			}
		}
	}
	return nil
}

func (s *server) handleOmniFrame(w http.ResponseWriter, r *http.Request) {
	var req omniFrameRequest
	r.Body = http.MaxBytesReader(w, r.Body, 16*1024*1024)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return
	}
	req.Mode = strings.ToLower(strings.TrimSpace(req.Mode))
	if req.Mode == "" {
		req.Mode = "camera"
	}
	if req.Mode != "camera" && req.Mode != "screen" {
		writeErr(w, http.StatusBadRequest, "mode must be camera or screen")
		return
	}
	if !validateDataURLImage(req.Image) {
		writeErr(w, http.StatusBadRequest, "image must be a data:image/...;base64 URL")
		return
	}

	cfg := omniGetConfig()
	sys := omniCameraSystem
	userText := "请描述这张摄像头画面里的人或物，一两句中文。"
	if req.Mode == "screen" {
		sys = omniScreenSystem
		userText = "截图尺寸 " + itoa(req.Width) + "x" + itoa(req.Height) + "。"
		if p := strings.TrimSpace(req.Prompt); p != "" {
			userText += "操作指令：" + p + "。"
		} else {
			userText += "根据画面给出下一步最合理的控制字段。"
		}
	}

	parts := []interface{}{
		map[string]interface{}{"type": "text", "text": userText},
		map[string]interface{}{"type": "image_url", "image_url": map[string]string{"url": req.Image}},
	}
	messages := []map[string]interface{}{
		{"role": "system", "content": sys},
	}
	// bounded short history (screen mode keeps the last few parsed actions as text)
	for _, h := range req.History {
		if (h.Role == "user" || h.Role == "assistant") && strings.TrimSpace(h.Content) != "" && len(messages) < 7 {
			messages = append(messages, map[string]interface{}{"role": h.Role, "content": h.Content})
		}
	}
	messages = append(messages, map[string]interface{}{"role": "user", "content": parts})

	maxTok := req.MaxTokens
	if maxTok <= 0 || maxTok > 512 {
		maxTok = cfg.MaxTokens
	}
	body := map[string]interface{}{
		"model":                cfg.Model,
		"messages":             messages,
		"max_tokens":           maxTok,
		"temperature":          cfg.Temperature,
		"chat_template_kwargs": map[string]interface{}{"enable_thinking": false},
	}
	payload, _ := json.Marshal(body)
	url := strings.TrimRight(cfg.BaseURL, "/") + "/chat/completions"
	hreq, err := http.NewRequestWithContext(r.Context(), "POST", url, strings.NewReader(string(payload)))
	if err != nil {
		writeJSON(w, http.StatusOK, omniFrameResponse{OK: false, Mode: req.Mode, Error: err.Error(), Model: cfg.Model})
		return
	}
	hreq.Header.Set("Content-Type", "application/json")
	if cfg.APIKey != "" {
		hreq.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	}
	hc := &http.Client{Timeout: time.Duration(cfg.TimeoutSec) * time.Second}
	t0 := time.Now()
	resp, err := hc.Do(hreq)
	if err != nil {
		writeJSON(w, http.StatusOK, omniFrameResponse{OK: false, Mode: req.Mode, Error: "upstream: " + err.Error(), Model: cfg.Model, LatencyMs: time.Since(t0).Milliseconds()})
		return
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		msg := string(raw)
		if len(msg) > 400 {
			msg = msg[:400]
		}
		writeJSON(w, http.StatusOK, omniFrameResponse{OK: false, Mode: req.Mode, Error: "upstream HTTP " + itoa(resp.StatusCode) + ": " + msg, Model: cfg.Model, LatencyMs: time.Since(t0).Milliseconds()})
		return
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage map[string]interface{} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		writeJSON(w, http.StatusOK, omniFrameResponse{OK: false, Mode: req.Mode, Error: "upstream invalid json", Model: cfg.Model})
		return
	}
	answer := ""
	if len(out.Choices) > 0 {
		answer = strings.TrimSpace(out.Choices[0].Message.Content)
	}
	res := omniFrameResponse{
		OK:        true,
		Mode:      req.Mode,
		Answer:    answer,
		LatencyMs: time.Since(t0).Milliseconds(),
		Model:     cfg.Model,
		Tokens:    out.Usage,
	}
	if req.Mode == "screen" {
		res.Action = parseControlJSON(answer)
	}
	slog.Debug("omni frame", "mode", req.Mode, "latency_ms", res.LatencyMs, "action", res.Action != nil)
	writeJSON(w, http.StatusOK, res)
}

var (
	omniExecMu     sync.Mutex
	omniSelfMu     sync.Mutex
	omniSelfTarget *omniControlAction
)

// handleOmniControlExecute is the demo executor for the parsed control JSON.
//
// Only self-driving actions are executed, and only inside the Omni page
// itself: a click is delivered to the page's own demo pad (not the OS cursor),
// which records it as the typing target; a following `type` fills the preview
// field; a following `key` records the key. Nothing here can touch other
// applications, so the demo can be driven end-to-end without ever taking over
// the operator's mouse/keyboard.
func (s *server) handleOmniControlExecute(w http.ResponseWriter, r *http.Request) {
	var act omniControlAction
	if err := json.NewDecoder(r.Body).Decode(&act); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid control action: "+err.Error())
		return
	}
	omniExecMu.Lock()
	defer omniExecMu.Unlock()
	a := strings.TrimSpace(act.Action)
	desc := describeControl(act)
	note := "demo 只在 Omni 页面内执行（页面内的演示输入区），不会驱动系统键鼠/SendInput"
	switch a {
	case "click", "double_click", "right_click":
		if act.X == nil || act.Y == nil || *act.X < 0 || *act.Y < 0 {
			writeJSON(w, http.StatusOK, map[string]interface{}{
				"executed": false, "action": a, "describe": desc,
				"error": "click 需要非负整数 x/y",
			})
			return
		}
		cp := act
		omniSelfMu.Lock()
		omniSelfTarget = &cp
		omniSelfMu.Unlock()
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"executed": true, "scope": "omni_demo_pad", "action": a, "describe": desc,
			"target": map[string]int{"x": *act.X, "y": *act.Y}, "note": note,
		})
	case "type":
		if strings.TrimSpace(act.Text) == "" {
			writeJSON(w, http.StatusOK, map[string]interface{}{
				"executed": false, "action": a, "describe": desc, "error": "type 需要非空 text",
			})
			return
		}
		omniSelfMu.Lock()
		target := omniSelfTarget
		omniSelfMu.Unlock()
		out := map[string]interface{}{
			"executed": true, "scope": "omni_demo_pad", "action": a, "describe": desc,
			"text": act.Text, "note": note,
		}
		if target != nil {
			out["target"] = map[string]int{"x": *target.X, "y": *target.Y}
		}
		writeJSON(w, http.StatusOK, out)
	case "key":
		if strings.TrimSpace(act.Key) == "" {
			writeJSON(w, http.StatusOK, map[string]interface{}{
				"executed": false, "action": a, "describe": desc, "error": "key 需要非空 key",
			})
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"executed": true, "scope": "omni_demo_pad", "action": a, "describe": desc,
			"key": act.Key, "note": note,
		})
	case "scroll", "wait", "done":
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"executed": false, "ack": true, "action": a, "describe": desc,
			"note": note + "；该动作在 demo 中仅确认，不做真实滚动/等待",
		})
	default:
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"executed": false, "action": a, "error": "unsupported action for demo",
		})
	}
}

func describeControl(a omniControlAction) string {
	coord := ""
	if a.X != nil && a.Y != nil {
		coord = " at (" + itoa(*a.X) + "," + itoa(*a.Y) + ")"
	}
	switch a.Action {
	case "click", "double_click", "right_click":
		return a.Action + coord
	case "type":
		return "type " + a.Text
	case "key":
		return "key " + a.Key
	case "scroll":
		return "scroll" + coord
	case "wait":
		return "wait"
	case "done":
		return "done: " + a.Summary
	}
	return a.Action
}

// ---- omni demo page -------------------------------------------------------

func (s *server) handleOmniPage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Write([]byte(omniPageHTML))
}

const omniPageHTML = `<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8">
<title>MiniCode Omni · 摄像头 / 屏幕共享 Demo</title>
<meta name="viewport" content="width=device-width, initial-scale=1">
<style>
:root{--bg:#0f1218;--card:#161b24;--line:#232a36;--txt:#e6e9ef;--mut:#8b98ad;--acc:#2a5cff}
*{box-sizing:border-box}
body{margin:0;background:var(--bg);color:var(--txt);font:14px/1.5 system-ui,-apple-system,"Segoe UI",sans-serif}
header{display:flex;gap:10px;align-items:center;flex-wrap:wrap;padding:10px 16px;background:var(--card);border-bottom:1px solid var(--line)}
h1{font-size:15px;margin:0 10px 0 0;font-weight:600}
.badge{font-size:12px;padding:2px 8px;border-radius:99px;background:#1e2531;color:var(--mut);border:1px solid var(--line)}
.badge.ok{color:#7ee787;border-color:#2ea043}
.badge.bad{color:#ff7b72;border-color:#f85149}
.wrap{display:grid;grid-template-columns:minmax(300px,1.1fr) minmax(320px,1fr);gap:12px;padding:12px}
@media(max-width:900px){.wrap{grid-template-columns:1fr}}
.card{background:var(--card);border:1px solid var(--line);border-radius:10px;padding:10px}
.card h2{font-size:13px;margin:0 0 8px;color:#9fb0c8;font-weight:500}
video,canvas.preview{width:100%;border-radius:8px;background:#000;aspect-ratio:16/9;object-fit:contain}
.row{display:flex;gap:8px;flex-wrap:wrap;align-items:center;margin:8px 0}
button{background:var(--acc);color:#fff;border:0;border-radius:6px;padding:7px 12px;font-size:13px;cursor:pointer}
button.ghost{background:#1e2531;border:1px solid #2f3a4c}
button:disabled{opacity:.45;cursor:not-allowed}
input,select{background:#1e2531;color:var(--txt);border:1px solid #2f3a4c;border-radius:6px;padding:6px 9px;font-size:13px}
input[type=number]{width:80px}
.muted{color:var(--mut);font-size:12px}
#answer{white-space:pre-wrap;font-size:14px;background:#1a2130;padding:10px;border-radius:6px;min-height:54px}
#action{font:13px/1.6 ui-monospace,Consolas,monospace;white-space:pre-wrap;background:#101725;border:1px solid #22314d;padding:10px;border-radius:6px;min-height:40px;color:#9cdcfe}
.kv{display:grid;grid-template-columns:auto 1fr;gap:2px 10px;font-size:12px}
.kv span:nth-child(odd){color:var(--mut)}
#log{max-height:260px;overflow:auto;font-size:12px;line-height:1.55}
#log .e{border-left:3px solid #3d6bff;padding:3px 8px;margin:4px 0;background:#1a2130;border-radius:0 5px 5px 0;white-space:pre-wrap}
#log .e.screen{border-left-color:#ff7a45}
#log .e.err{border-left-color:#f85149}
label.chk{display:inline-flex;gap:6px;align-items:center;font-size:13px}
</style></head><body>
<header>
 <h1>MiniCode Omni · 视觉输入 Demo</h1>
 <span class="badge" id="svc">检测服务…</span>
 <span class="badge" id="model"></span>
 <a href="/" style="color:#9fb0c8;font-size:12px;margin-left:auto">← 回到 MiniCode 主界面</a>
</header>
<div class="wrap">
 <div class="card">
  <h2>摄像头 · 看拍到的东西即刻描述</h2>
  <video id="cam" autoplay playsinline muted></video>
  <div class="row">
   <label>采样间隔 <input id="camInt" type="number" value="1.5" min="0.3" max="30" step="0.1"> 秒</label>
   <label>画面分辨率 <select id="camSize">
     <option value="384">384px</option><option value="512" selected>512px</option><option value="768">768px</option>
   </select></label>
   <button id="btnCam" onclick="startCam()">打开摄像头</button>
   <button class="ghost" id="btnCamStop" onclick="stopCam()" disabled>停止</button>
  </div>
  <div class="row">
   <label class="chk"><input id="camAuto" type="checkbox" checked> 自动每 N 秒描述</label>
   <button class="ghost" id="btnCamAsk" onclick="askCam()" disabled>立刻描述一次</button>
  </div>
  <div class="card" style="padding:8px;margin-top:8px;background:#121821">
   <h2 style="margin:0 0 6px">摄像头描述</h2>
   <div id="answer" class="muted">尚未打开摄像头</div>
  </div>
 </div>

 <div class="card">
  <h2>屏幕共享 · 产出极简鼠标键盘控制字段（电脑操控）</h2>
  <video id="scr" autoplay playsinline muted></video>
  <div class="row">
   <label>采样间隔 <input id="scrInt" type="number" value="2" min="0.5" max="30" step="0.5"> 秒</label>
   <label>画面分辨率 <select id="scrSize">
     <option value="768">768px</option><option value="1024" selected>1024px</option><option value="1280">1280px</option>
   </select></label>
   <button id="btnScr" onclick="startScr()">共享屏幕</button>
   <button class="ghost" id="btnScrStop" onclick="stopScr()" disabled>停止</button>
  </div>
  <div class="row">
   <input id="goal" placeholder="操作指令（可留空：让模型看当前屏幕给下一步控制）" style="flex:1;min-width:200px">
   <label class="chk"><input id="scrAuto" type="checkbox" checked> 自动采样</label>
   <button class="ghost" id="btnScrAsk" onclick="askScr()" disabled>分析一次</button>
  </div>
  <div class="row">
   <button class="ghost" id="btnExec" onclick="execAction()" disabled>下发执行（demo 只在页面内演示输入区生效）</button>
   <span class="muted" id="execNote"></span>
  </div>
  <div id="action" class="muted">尚未分析</div>
  <div class="card" id="padWrap" style="padding:8px;margin-top:8px;background:#121821">
   <h2 style="margin:0 0 6px">页面内演示输入区（demo pad · 不下发系统键鼠）</h2>
   <div id="pad" style="position:relative;width:100%;aspect-ratio:16/10;background:#0c1220;border:1px dashed #2f3a4c;border-radius:6px;overflow:hidden;cursor:crosshair">
     <div id="marker" style="display:none;position:absolute;width:14px;height:14px;margin:-7px 0 0 -7px;border-radius:50%;background:#ff7a45;box-shadow:0 0 0 4px rgba(255,122,69,.25)"></div>
   </div>
   <div class="row" style="margin:6px 0 0">
     <input id="padText" placeholder="模型点击后 type 的文本会填到这里" style="flex:1;min-width:180px" readonly>
     <span class="badge" id="padKey">key: -</span>
     <span class="muted" id="padTarget">target: -</span>
   </div>
  </div>
  <div class="card" style="padding:8px;margin-top:8px;background:#121821">
   <h2 style="margin:0 0 6px">运行指标</h2>
   <div class="kv" id="kv"></div>
  </div>
 </div>

 <div class="card" style="grid-column:1/-1">
  <h2>事件流</h2>
  <div id="log"><div class="muted">等待开始…</div></div>
 </div>
</div>
<script>
const $=id=>document.getElementById(id);
let cam={stream:null,timer:null,busy:false}, scr={stream:null,timer:null,busy:false};
let lastAction=null, lastFrameW=0, lastFrameH=0;
let metrics={camCalls:0,camFrames:0,scrCalls:0,scrFrames:0,camLat:0,scrLat:0};

function log(kind,text){
  const box=$('log'); if(box.firstChild && box.firstChild.classList && box.firstChild.classList.contains('muted')) box.innerHTML='';
  const d=document.createElement('div'); d.className='e '+(kind||'');
  const t=new Date().toLocaleTimeString('zh-CN',{hour12:false});
  d.textContent='['+t+'] '+text; box.prepend(d);
  while(box.children.length>60) box.lastChild.remove();
}
function kv(){
  $('kv').innerHTML=[
    ['摄像头采样/成功',metrics.camFrames+' / '+metrics.camCalls],
    ['屏幕采样/成功',metrics.scrFrames+' / '+metrics.scrCalls],
    ['摄像头平均延迟',metrics.camCalls?(metrics.camLat/metrics.camCalls).toFixed(0)+' ms':'-'],
    ['屏幕平均延迟',metrics.scrCalls?(metrics.scrLat/metrics.scrCalls).toFixed(0)+' ms':'-'],
  ].map(([a,b])=>'<span>'+a+'</span><span>'+b+'</span>').join('');
}

async function refreshStatus(){
  try{
    const s=await (await fetch('/api/omni/status')).json();
    const el=$('svc');
    if(s.reachable){ el.className='badge ok'; el.textContent='视觉服务在线'; }
    else { el.className='badge bad'; el.textContent='视觉服务不可达: '+(s.error||''); }
    $('model').textContent='模型: '+s.model+' · '+s.base_url;
  }catch(e){ $('svc').className='badge bad'; $('svc').textContent='状态查询失败'; }
}

async function grabFrame(video, maxSide){
  const vw=video.videoWidth||1280, vh=video.videoHeight||720;
  const scale=Math.min(1,maxSide/Math.max(vw,vh));
  const w=Math.max(64,Math.round(vw*scale)), h=Math.max(64,Math.round(vh*scale));
  const cv=document.createElement('canvas'); cv.width=w; cv.height=h;
  cv.getContext('2d').drawImage(video,0,0,w,h);
  return {dataUrl:cv.toDataURL('image/jpeg',0.72), w, h, vw, vh};
}

async function postFrame(mode,dataUrl,w,h,prompt){
  const r=await fetch('/api/omni/frame',{method:'POST',headers:{'Content-Type':'application/json'},
    body:JSON.stringify({mode:mode,image:dataUrl,prompt:prompt||'',width:w,height:h})});
  if(!r.ok) throw new Error(await r.text());
  return await r.json();
}

async function startCam(){
  try{
    cam.stream=await navigator.mediaDevices.getUserMedia({video:{width:{ideal:1280},height:{ideal:720}},audio:false});
  }catch(e){ log('err','打开摄像头失败: '+e.message); return; }
  const v=$('cam'); v.srcObject=cam.stream; await v.play().catch(()=>{});
  $('btnCam').disabled=true; $('btnCamStop').disabled=false; $('btnCamAsk').disabled=false;
  log('','摄像头已打开');
  const iv=Math.max(300,+$('camInt').value*1000||1500);
  if(cam.timer) clearInterval(cam.timer);
  cam.timer=setInterval(()=>{ if($('camAuto').checked) askCam(); },iv);
  if($('camAuto').checked) askCam();
}
function stopCam(){
  if(cam.timer){clearInterval(cam.timer);cam.timer=null;}
  if(cam.stream){cam.stream.getTracks().forEach(t=>t.stop());cam.stream=null;}
  const v=$('cam'); v.srcObject=null;
  $('btnCam').disabled=false; $('btnCamStop').disabled=true; $('btnCamAsk').disabled=true;
  log('','摄像头已停止');
}
async function askCam(){
  if(!cam.stream||cam.busy) return; cam.busy=true;
  try{
    const f=await grabFrame($('cam'),+$('camSize').value||512);
    metrics.camCalls++;
    const r=await postFrame('camera',f.dataUrl,f.w,f.h,'');
    if(r.ok){ metrics.camFrames++; metrics.camLat+=r.latency_ms||0;
      $('answer').classList.remove('muted'); $('answer').textContent=r.answer||'(空回答)';
      log('','摄像头('+f.w+'x'+f.h+' · '+r.latency_ms+'ms): '+(r.answer||''));
    } else { log('err','摄像头失败: '+(r.error||'')); $('answer').textContent='错误: '+(r.error||''); }
  }catch(e){ log('err','摄像头请求失败: '+e.message); }
  finally{ cam.busy=false; kv(); }
}

async function startScr(){
  try{
    scr.stream=await navigator.mediaDevices.getDisplayMedia({video:{frameRate:10},audio:false});
  }catch(e){ log('err','屏幕共享被取消/失败: '+e.message); return; }
  const v=$('scr'); v.srcObject=scr.stream; await v.play().catch(()=>{});
  $('btnScr').disabled=true; $('btnScrStop').disabled=false; $('btnScrAsk').disabled=false;
  scr.stream.getVideoTracks()[0].addEventListener('ended',()=>stopScr());
  log('screen','屏幕共享已开始');
  const iv=Math.max(500,+$('scrInt').value*1000||2000);
  if(scr.timer) clearInterval(scr.timer);
  scr.timer=setInterval(()=>{ if($('scrAuto').checked) askScr(); },iv);
  if($('scrAuto').checked) askScr();
}
function stopScr(){
  if(scr.timer){clearInterval(scr.timer);scr.timer=null;}
  if(scr.stream){scr.stream.getTracks().forEach(t=>t.stop());scr.stream=null;}
  $('scr').srcObject=null;
  $('btnScr').disabled=false; $('btnScrStop').disabled=true; $('btnScrAsk').disabled=true;
  log('screen','屏幕共享已停止');
}
async function askScr(){
  if(!scr.stream||scr.busy) return; scr.busy=true;
  try{
    const f=await grabFrame($('scr'),+$('scrSize').value||1024);
    lastFrameW=f.w; lastFrameH=f.h;
    metrics.scrCalls++;
    const r=await postFrame('screen',f.dataUrl,f.w,f.h,$('goal').value.trim());
    if(r.ok){ metrics.scrFrames++; metrics.scrLat+=r.latency_ms||0;
      lastAction=r.action||null;
      $('btnExec').disabled=!lastAction;
      $('action').classList.remove('muted');
      $('action').textContent=(lastAction?JSON.stringify(lastAction,null,2):'(未能解析为控制字段)')+'\n'+ (r.answer||'');
      log('screen','屏幕('+f.w+'x'+f.h+' · '+r.latency_ms+'ms): '+(r.answer||''));
    } else { log('err','屏幕分析失败: '+(r.error||'')); $('action').textContent='错误: '+(r.error||''); }
  }catch(e){ log('err','屏幕请求失败: '+e.message); }
  finally{ scr.busy=false; kv(); }
}

async function execAction(){
  if(!lastAction) return;
  try{
    const r=await fetch('/api/omni/control/execute',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify(lastAction)});
    const j=await r.json();
    applyExec(j);
    $('execNote').textContent = j.executed?('已在 demo 输入区执行: '+(j.describe||'')):((j.error||j.note||'未执行')+' → '+(j.describe||''));
    log('', '下发控制字段: '+(j.describe||JSON.stringify(lastAction))+' · '+(j.scope||j.note||''));
  }catch(e){ log('err','下发失败: '+e.message); }
}

// Apply an executed demo action to the in-page pad (never touches the OS).
function applyExec(j){
  if(!j || !j.executed) return;
  const pad=$('pad'), mk=$('marker');
  if(j.target && j.action && j.action.indexOf('click')>=0){
    // position by ratio relative to the screenshot the model saw (sent width/height)
    const sx=lastFrameW||1, sy=lastFrameH||1;
    mk.style.display='block';
    mk.style.left=((j.target.x/sx)*100)+'%';
    mk.style.top=((j.target.y/sy)*100)+'%';
    $('padTarget').textContent='target: ('+j.target.x+','+j.target.y+')';
  }
  if(j.action==='type' && typeof j.text==='string'){
    $('padText').value=j.text;
  }
  if(j.action==='key' && j.key){
    $('padKey').textContent='key: '+j.key;
  }
}

refreshStatus(); kv();
setInterval(refreshStatus,15000);
</script></body></html>`
