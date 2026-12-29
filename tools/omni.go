package tools

// Omni tools put native window control into the ORIGINAL MiniCode session.
// They do not ask a second model to decide actions: the chat model sees the
// screenshot as a normal image tool-result, decides, calls omni_act, and sees
// the next screenshot in the same conversation context.  All input here is the
// background window-message path; these tools never opt into system input.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/user/mini_code/provider"
)

const (
	omniDefaultEngine  = "http://127.0.0.1:9022"
	omniDefaultFPS     = 8.0
	omniDefaultMaxSide = 1080
)

func omniEngineURL() string {
	if v := strings.TrimSpace(os.Getenv("OMNI_ENGINE_URL")); v != "" {
		return strings.TrimRight(v, "/")
	}
	return omniDefaultEngine
}

func omniHTTP(method, path string, body any, timeout time.Duration) (int, http.Header, []byte, error) {
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, nil, nil, err
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, omniEngineURL()+path, rd)
	if err != nil {
		return 0, nil, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := (&http.Client{Timeout: timeout}).Do(req)
	if err != nil {
		return 0, nil, nil, fmt.Errorf("Omni 本地引擎不可达（%s）：%w", omniEngineURL(), err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 12<<20))
	if err != nil {
		return resp.StatusCode, resp.Header, nil, err
	}
	return resp.StatusCode, resp.Header, raw, nil
}

type omniWindow struct {
	Hwnd      int    `json:"hwnd"`
	Title     string `json:"title"`
	Proc      string `json:"proc"`
	Class     string `json:"class"`
	Rect      []int  `json:"rect"`
	W         int    `json:"w"`
	H         int    `json:"h"`
	Minimized bool   `json:"minimized"`
}

type omniSessionState struct {
	OK     bool `json:"ok"`
	Active bool `json:"active"`
	Link   struct {
		Connected bool `json:"connected"`
	} `json:"link"`
	Stream *struct {
		Ready          bool       `json:"ready"`
		Screen         bool       `json:"screen"`
		Window         omniWindow `json:"window"`
		Frame          []int      `json:"frame"`
		SnapshotTS     float64    `json:"snapshot_ts"`
		SnapshotSeq    int64      `json:"snapshot_seq"`
		InputMode      string     `json:"input_mode"`
		CaptureBackend string     `json:"capture_backend"`
		Grid           bool       `json:"grid"`
		Error          string     `json:"error"`
	} `json:"stream"`
	Error string `json:"error"`
}

func omniState() (*omniSessionState, error) {
	code, _, raw, err := omniHTTP(http.MethodGet, "/live/session/state", nil, 15*time.Second)
	if err != nil {
		return nil, err
	}
	var st omniSessionState
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, fmt.Errorf("session/state invalid JSON (HTTP %d): %s", code, omniBrief(raw))
	}
	if !st.OK && st.Error != "" {
		return nil, fmt.Errorf("%s", st.Error)
	}
	return &st, nil
}

func omniWindows() ([]omniWindow, error) {
	code, _, raw, err := omniHTTP(http.MethodGet, "/windows", nil, 30*time.Second)
	if err != nil {
		return nil, err
	}
	var out struct {
		OK      bool         `json:"ok"`
		Windows []omniWindow `json:"windows"`
		Error   string       `json:"error"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("windows invalid JSON (HTTP %d): %s", code, omniBrief(raw))
	}
	if !out.OK {
		return nil, fmt.Errorf("%s", out.Error)
	}
	return out.Windows, nil
}

func omniBrief(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}

func omniInt(v any) (int, bool) {
	switch x := v.(type) {
	case float64:
		return int(x), x == float64(int(x))
	case int:
		return x, true
	case int64:
		return int(x), true
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(x))
		return n, err == nil
	}
	return 0, false
}

func omniTokenString(v any) string {
	if v == nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case int64:
		return strconv.FormatInt(x, 10)
	case int:
		return strconv.Itoa(x)
	}
	return strings.TrimSpace(fmt.Sprint(v))
}

// ---- omni_windows ---------------------------------------------------------

type OmniWindowsTool struct{}

func NewOmniWindowsTool() *OmniWindowsTool { return &OmniWindowsTool{} }
func (t *OmniWindowsTool) Name() string    { return "omni_windows" }
func (t *OmniWindowsTool) IsHidden() bool  { return false }
func (t *OmniWindowsTool) Description() string {
	return "List visible top-level Windows application windows with hwnd, title, process, size and minimized flag. " +
		"Use this to pick the hwnd for omni_look. The list includes windows merely because they are visible; " +
		"a minimized window cannot be captured by background Omni and must be restored by the user first."
}
func (t *OmniWindowsTool) Parameters() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{}, "required": []string{}}
}
func (t *OmniWindowsTool) Execute(ctx context.Context, params map[string]any) (*ToolResult, error) {
	wins, err := omniWindows()
	if err != nil {
		return NewTextResult("Error: " + err.Error()), nil
	}
	type row struct {
		Hwnd      int    `json:"hwnd"`
		Title     string `json:"title"`
		Proc      string `json:"proc"`
		W         int    `json:"w"`
		H         int    `json:"h"`
		Minimized bool   `json:"minimized"`
	}
	rows := make([]row, 0, len(wins))
	for _, w := range wins {
		rows = append(rows, row{w.Hwnd, w.Title, w.Proc, w.W, w.H, w.Minimized})
	}
	raw, _ := json.MarshalIndent(map[string]any{"count": len(rows), "windows": rows}, "", " ")
	return NewTextResult(string(raw) +
		"\n\nNext: call omni_look with the chosen hwnd. Omni uses the target's own window messages " +
		"(no physical mouse movement and no foreground switch)."), nil
}

// ---- omni_look ------------------------------------------------------------

type OmniLookTool struct{}

func NewOmniLookTool() *OmniLookTool   { return &OmniLookTool{} }
func (t *OmniLookTool) Name() string   { return "omni_look" }
func (t *OmniLookTool) IsHidden() bool { return false }
func (t *OmniLookTool) Description() string {
	return "Observe one native Windows application window and RETURN ITS SCREENSHOT AS AN IMAGE in this " +
		"conversation (no separate vision-agent session and no read_image step). Pick an hwnd from omni_windows, " +
		"or pass window/proc substring text. Reusing the current background target is allowed with no selector. " +
		"The result includes a snapshot token; pass it to omni_act. Coordinates are normalized 0..1000 over the " +
		"attached screenshot. Capture uses Windows Graphics Capture so a covered window can still be observed " +
		"without bringing it to the foreground. A minimized window is refused; do not restore it automatically. " +
		"All omni_* input is background window messages only; this tool never moves the system pointer or changes foreground."
}
func (t *OmniLookTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"hwnd":   map[string]any{"type": "integer", "description": "Exact window handle from omni_windows."},
			"window": map[string]any{"type": "string", "description": "Case-insensitive window title substring (used when hwnd is absent)."},
			"proc":   map[string]any{"type": "string", "description": "Case-insensitive process-name substring, e.g. notepad.exe (used when hwnd is absent)."},
			"max_side": map[string]any{"type": "integer", "minimum": 384, "maximum": 1600,
				"description": "Longest side of the JPEG returned into context (default 1080)."},
		},
		"required": []string{},
	}
}

func omniPickWindow(params map[string]any) (int, error) {
	if v, ok := omniInt(params["hwnd"]); ok && v > 0 {
		return v, nil
	}
	title := strings.ToLower(strings.TrimSpace(strParam(params, "window")))
	proc := strings.ToLower(strings.TrimSpace(strParam(params, "proc")))
	if title != "" || proc != "" {
		wins, err := omniWindows()
		if err != nil {
			return 0, err
		}
		best := omniWindow{Hwnd: 0}
		for _, w := range wins {
			if title != "" && !strings.Contains(strings.ToLower(w.Title), title) {
				continue
			}
			if proc != "" && !strings.Contains(strings.ToLower(w.Proc), proc) {
				continue
			}
			area := w.W * w.H
			if best.Hwnd == 0 || (!w.Minimized && best.Minimized) ||
				(w.Minimized == best.Minimized && area > best.W*best.H) {
				best = w
			}
		}
		if best.Hwnd == 0 {
			return 0, fmt.Errorf("找不到匹配窗口（window=%q proc=%q）；先用 omni_windows 看标题/进程", title, proc)
		}
		return best.Hwnd, nil
	}
	st, err := omniState()
	if err != nil {
		return 0, err
	}
	if st.Active && st.Stream != nil && st.Stream.Window.Hwnd > 0 && !st.Stream.Screen &&
		st.Stream.InputMode == "background" {
		return st.Stream.Window.Hwnd, nil
	}
	if st.Active && st.Stream != nil && st.Stream.InputMode == "system_gated" {
		return 0, fmt.Errorf("当前 /omni 会话允许了系统输入；omni_look 不复用这种会话。请提供 hwnd（会用后台窗口消息新建目标）")
	}
	return 0, fmt.Errorf("还没有选择窗口；先调用 omni_windows 并把 hwnd 传给 omni_look")
}

type omniFrame struct {
	JPG     []byte
	Token   string
	Seq     int64
	W, H    int
	Rect    []int
	Hwnd    int
	Mode    string
	Backend string
}

func omniFetchFrame() (*omniFrame, error) {
	code, hdr, raw, err := omniHTTP(http.MethodGet, "/live/session/frame", nil, 20*time.Second)
	if err != nil {
		return nil, err
	}
	if code != http.StatusOK || len(raw) < 100 {
		return nil, fmt.Errorf("没有会话画面（HTTP %d）：%s", code, omniBrief(raw))
	}
	f := &omniFrame{JPG: raw, Token: strings.TrimSpace(hdr.Get("X-Omni-Snapshot-Ts")),
		Mode:    strings.TrimSpace(hdr.Get("X-Omni-Input-Mode")),
		Backend: strings.TrimSpace(hdr.Get("X-Omni-Capture-Backend"))}
	f.Seq, _ = strconv.ParseInt(strings.TrimSpace(hdr.Get("X-Omni-Snapshot-Seq")), 10, 64)
	f.W, _ = strconv.Atoi(hdr.Get("X-Omni-Frame-Width"))
	f.H, _ = strconv.Atoi(hdr.Get("X-Omni-Frame-Height"))
	f.Hwnd, _ = strconv.Atoi(hdr.Get("X-Omni-Window-Hwnd"))
	for _, p := range strings.Split(hdr.Get("X-Omni-Window-Rect"), ",") {
		if n, e := strconv.Atoi(strings.TrimSpace(p)); e == nil {
			f.Rect = append(f.Rect, n)
		}
	}
	if f.Token == "" || f.W < 2 || f.H < 2 {
		return nil, fmt.Errorf("会话画面缺少几何头信息；请确认 9022 运行的是当前 Omni 引擎")
	}
	return f, nil
}

func omniImageParts(f *omniFrame, text string) []provider.ContentPart {
	return []provider.ContentPart{
		provider.NewTextPart(text),
		provider.NewImagePart("data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(f.JPG)),
	}
}

func omniWaitReady(deadline time.Time) (*omniSessionState, error) {
	var last string
	for time.Now().Before(deadline) {
		st, err := omniState()
		if err == nil && st.Active && st.Stream != nil && st.Stream.Ready && len(st.Stream.Frame) == 2 {
			return st, nil
		}
		if err != nil {
			last = err.Error()
		} else if st.Stream != nil && st.Stream.Error != "" {
			last = st.Stream.Error
		}
		time.Sleep(90 * time.Millisecond)
	}
	if last != "" {
		return nil, fmt.Errorf("等待首帧超时：%s", last)
	}
	return nil, fmt.Errorf("等待首帧超时（窗口最小化、不可见或抓帧失败均会拒绝）")
}

func (t *OmniLookTool) Execute(ctx context.Context, params map[string]any) (*ToolResult, error) {
	hwnd, err := omniPickWindow(params)
	if err != nil {
		return NewTextResult("Error: " + err.Error()), nil
	}
	maxSide := omniDefaultMaxSide
	if v := intParam(params, "max_side", maxSide); v >= 384 && v <= 1600 {
		maxSide = v
	}
	st, err := omniState()
	if err != nil {
		return NewTextResult("Error: " + err.Error()), nil
	}
	reuse := st.Active && st.Stream != nil && st.Stream.Window.Hwnd == hwnd &&
		!st.Stream.Screen && st.Stream.InputMode == "background" && st.Stream.Ready && st.Stream.Grid
	if !reuse {
		body := map[string]any{
			"hwnd": hwnd, "fps": omniDefaultFPS, "max_side": maxSide,
			"jpeg_quality": 80, "grid": true, "allow_system_input": false,
		}
		code, _, raw, err := omniHTTP(http.MethodPost, "/live/session/start", body, 30*time.Second)
		if err != nil {
			return NewTextResult("Error: " + err.Error()), nil
		}
		var started struct {
			OK    bool   `json:"ok"`
			Error string `json:"error"`
		}
		_ = json.Unmarshal(raw, &started)
		if code != http.StatusOK || !started.OK {
			return NewTextResult(fmt.Sprintf("Error: Omni 无法开始后台观察（hwnd=%d，HTTP %d）：%s", hwnd, code, firstNonEmpty(started.Error, omniBrief(raw)))), nil
		}
	}
	st, err = omniWaitReady(time.Now().Add(8 * time.Second))
	if err != nil {
		return NewTextResult("Error: " + err.Error()), nil
	}
	f, err := omniFetchFrame()
	if err != nil {
		return NewTextResult("Error: " + err.Error()), nil
	}
	if f.Mode != "background" {
		return NewTextResult(fmt.Sprintf("Error: Omni 当前输入模式为 %q，不是后台窗口消息；omni_look 不会使用系统输入。", f.Mode)), nil
	}
	title, proc := "", ""
	if st.Stream != nil {
		title, proc = st.Stream.Window.Title, st.Stream.Window.Proc
	}
	backend := f.Backend
	if backend == "" && st.Stream != nil {
		backend = st.Stream.CaptureBackend
	}
	text := fmt.Sprintf("Omni observation from window %q (hwnd=%d, proc=%s), frame %dx%d, capture backend %q.\n"+
		"Snapshot token: %s\n"+
		"The attached screenshot belongs to this message in the current chat context. Do not call read_image for it.\n"+
		"A 0..1000 coordinate grid matching those coordinates is burnt into the image (x labels on top, y labels on the left).\n"+
		"Call omni_act with this snapshot_token and normalized coordinates x/y in 0..1000 (left→right, top→bottom). "+
		"Each omni_act result returns a fresh screenshot and its new token. The window may be covered or in the background; "+
		"this observation did not move the system pointer or change the foreground.",
		title, f.Hwnd, proc, f.W, f.H, backend, f.Token)
	return NewImageResult(omniImageParts(f, text)), nil
}

// ---- omni_act -------------------------------------------------------------

var omniAllowedActions = map[string]bool{
	"click": true, "double_click": true, "right_click": true,
	"drag": true, "type": true, "key": true, "scroll": true, "wait": true,
}

type OmniActTool struct{}

func NewOmniActTool() *OmniActTool    { return &OmniActTool{} }
func (t *OmniActTool) Name() string   { return "omni_act" }
func (t *OmniActTool) IsHidden() bool { return false }
func (t *OmniActTool) Description() string {
	return "Execute ONE background window-message action against the window in the referenced omni_look/omni_act screenshot, " +
		"then RETURN THE NEXT SCREENSHOT as an image in this same session context. Pass snapshot_token exactly as returned. " +
		"Every screenshot carries a 0..1000 ruler grid matching normalized coordinates. Actions: click/double_click/right_click(x,y), " +
		"drag(x,y,x2,y2), type(text), key(key e.g. Enter or Ctrl+C, optional repeat 1..20), scroll(x,y,dy where dy>0 scrolls down), wait. " +
		"For a key whose each press is predictable (e.g. moving one grid cell in a puzzle), use repeat to send a short batch instead of " +
		"one model call per press. A small VIRTUAL pointer/key badge may be overlaid on the next screenshot: it is feedback for your " +
		"previous action, not part of the application. Older Omni screenshots may be low-resolution history previews; the newest is authoritative. " +
		"Input is only PostMessage to the selected window: no system mouse, no clipboard, no foreground activation. " +
		"dispatched true/posting success is not proof of effect — inspect the returned screenshot and verify. " +
		"If the window moved, the token is stale, or background input is unsupported (e.g. UWP/WPF/WinUI may ignore it), " +
		"report the limitation or ask for user help; never silently switch to real input. System input is an explicit /omni UI opt-in, not available here."
}
func (t *OmniActTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"snapshot_token": map[string]any{"type": "string",
				"description": "Exact token from the latest omni_look or omni_act image. Required."},
			"action": map[string]any{"type": "string",
				"enum": []string{"click", "double_click", "right_click", "drag", "type", "key", "scroll", "wait"}},
			"x":    map[string]any{"type": "number", "description": "0..1000 normalized x over the referenced screenshot."},
			"y":    map[string]any{"type": "number", "description": "0..1000 normalized y over the referenced screenshot."},
			"x2":   map[string]any{"type": "number", "description": "Drag end x (0..1000 normalized)."},
			"y2":   map[string]any{"type": "number", "description": "Drag end y (0..1000 normalized)."},
			"text": map[string]any{"type": "string", "description": "Text for the type action."},
			"key":  map[string]any{"type": "string", "description": "Key chord for the key action, e.g. Enter, Tab, Esc, Ctrl+C."},
			"dy":   map[string]any{"type": "integer", "description": "Scroll wheel notches; positive scrolls down, negative scrolls up."},
			"repeat": map[string]any{"type": "integer", "minimum": 1, "maximum": 20,
				"description": "For key only: send the same key this many times in one call (default 1). Use only when each press is predictable, e.g. one step on a grid."},
		},
		"required": []string{"snapshot_token", "action"},
	}
}

func (t *OmniActTool) Execute(ctx context.Context, params map[string]any) (*ToolResult, error) {
	token := omniTokenString(params["snapshot_token"])
	if token == "" {
		return NewTextResult("Error: missing snapshot_token. Call omni_look after the last screenshot and pass its token."), nil
	}
	name := strings.TrimSpace(strParam(params, "action"))
	if !omniAllowedActions[name] {
		return NewTextResult(fmt.Sprintf("Error: unknown or unsupported omni_act action %q. Use click, double_click, right_click, drag, type, key, scroll, or wait.", name)), nil
	}
	act := map[string]any{"action": name}
	for _, k := range []string{"x", "y", "x2", "y2", "text", "key", "dy", "repeat"} {
		if v, ok := params[k]; ok && v != nil {
			act[k] = v
		}
	}
	code, _, raw, err := omniHTTP(http.MethodPost, "/live/session/act",
		map[string]any{"action": act, "snapshot_ts": token}, 60*time.Second)
	if err != nil {
		return NewTextResult("Error: " + err.Error()), nil
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return NewTextResult(fmt.Sprintf("Error: action/result invalid JSON (HTTP %d): %s", code, omniBrief(raw))), nil
	}
	ok, _ := out["ok"].(bool)
	if !ok || code != http.StatusOK {
		detail, _ := json.Marshal(out)
		return NewTextResult("Error: Omni background action was not dispatched: " + string(detail) +
			"\nIf this says UNSUPPORTED/WINDOW_CHANGED, do not silently switch to real mouse/keyboard. " +
			"Report the limitation or ask the user; system input is only an explicit /omni UI opt-in."), nil
	}
	oldSeq := int64(-1)
	if v, ok := out["snapshot_seq"].(float64); ok {
		oldSeq = int64(v)
	}
	actionTS, _ := out["action_ts"].(float64)
	summary := omniActionSummary(out)
	// The first frame with a timestamp after action_ts can still be captured
	// before the browser handles the key/click and redraws.  The virtual action
	// overlay is drawn before that redraw, so timestamp freshness alone is not
	// enough.  Worse, the first visibly changed frame can still be a CSS
	// animation in progress: returning that one made the board look off by a
	// cell and the model kept undoing good moves.  Compare successive frames
	// and return only after they stop changing (or, for a no-op, after a short
	// bounded wait).  This is adaptive instead of the old unconditional sleep.
	waitStarted := time.Now()
	if actionTS > 0 {
		time.Sleep(15 * time.Millisecond)
	} else {
		time.Sleep(100 * time.Millisecond)
	}
	var fresh *omniFrame
	var previousVisual *image.Gray
	lastToken := ""
	sawVisualChange := false
	settled := false
	noChangeDeadline := waitStarted.Add(400 * time.Millisecond)
	deadline := waitStarted.Add(3 * time.Second)
	for time.Now().Before(deadline) {
		ff, fe := omniFetchFrame()
		if fe == nil && (ff.Seq > oldSeq || oldSeq < 0) {
			afterAction := actionTS <= 0
			if !afterAction {
				if ts, e := strconv.ParseFloat(ff.Token, 64); e == nil && ts > actionTS {
					afterAction = true
				}
			}
			if afterAction {
				if fresh == nil {
					fresh = ff
					if actionTS <= 0 {
						// Legacy/fake engines without an action_ts cannot
						// distinguish a render delay; keep the old behaviour.
						break
					}
					g, err := omniGrayJPEG(ff.JPG)
					if err != nil {
						// A fake or non-standard test JPEG must not stall the
						// tool forever; preserve the first-new-frame fallback.
						break
					}
					previousVisual = g
					lastToken = ff.Token
				} else if ff.Token != lastToken {
					lastToken = ff.Token
					g, err := omniGrayJPEG(ff.JPG)
					if err != nil {
						fresh = ff
						break
					}
					changed := omniVisualChange(previousVisual, g)
					previousVisual = g
					fresh = ff
					if changed {
						sawVisualChange = true
					} else if sawVisualChange {
						settled = true
						break
					}
				}
				if previousVisual != nil && !sawVisualChange && time.Now().After(noChangeDeadline) {
					break
				}
			}
		}
		time.Sleep(35 * time.Millisecond)
	}
	text := fmt.Sprintf("Omni action %s was posted via background window messages.\nResult: %s\n"+
		"dispatched=true only means the window message was queued; it is not proof the UI changed. "+
		"Verify the attached next screenshot before deciding the next action; do not blindly repeat a Step whose effect is unclear.",
		name, summary)
	if fresh == nil {
		return NewTextResult(text + "\nWarning: no newer frame arrived within 3 s. Call omni_look to get a fresh screenshot/token before another action."), nil
	}
	if previousVisual != nil && !sawVisualChange {
		text += "\nWarning: no visible change was detected within 400 ms after this action. It may have been blocked, ignored, or not rendered yet; verify the frame and change strategy instead of blindly repeating."
	} else if sawVisualChange && !settled {
		text += "\nWarning: the screenshot was still changing when the wait ended; this frame may be mid-animation. Verify it before deciding the next action."
	}
	text += fmt.Sprintf("\nNext snapshot token: %s\nFresh frame: %dx%d after action.\n"+
		"The ruler grid matches normalized coordinates. A VIRTUAL pointer/key badge, if present, is only feedback for the previous action; "+
		"it is not application UI. Older Omni screenshots may be compressed history previews.", fresh.Token, fresh.W, fresh.H)
	return NewImageResult(omniImageParts(fresh, text)), nil
}

// omniActionSummary keeps the useful execution facts without repeating the
// whole state/hash payload of /live/session/act in every turn's transcript.
func omniActionSummary(out map[string]any) string {
	keep := map[string]any{}
	for _, k := range []string{"ok", "executed", "dispatched", "input_mode", "exec_ms",
		"snapshot_ts", "snapshot_seq", "action_ts", "error", "error_code", "repeat"} {
		if v, ok := out[k]; ok && v != nil {
			keep[k] = v
		}
	}
	if ex, ok := out["exec"].(map[string]any); ok && ex["repeat"] != nil {
		keep["repeat"] = ex["repeat"]
	}
	b, _ := json.Marshal(keep)
	return string(b)
}

// ---- omni_stop ------------------------------------------------------------

type OmniStopTool struct{}

func NewOmniStopTool() *OmniStopTool   { return &OmniStopTool{} }
func (t *OmniStopTool) Name() string   { return "omni_stop" }
func (t *OmniStopTool) IsHidden() bool { return false }
func (t *OmniStopTool) Description() string {
	return "Stop the Omni local window stream after you finish a computer-use task. It does not close the selected application. " +
		"You normally need only one omni_stop at the end; starting a different omni_look target also replaces the old stream."
}
func (t *OmniStopTool) Parameters() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{}, "required": []string{}}
}
func (t *OmniStopTool) Execute(ctx context.Context, params map[string]any) (*ToolResult, error) {
	code, _, raw, err := omniHTTP(http.MethodPost, "/live/session/stop", map[string]any{}, 10*time.Second)
	if err != nil {
		return NewTextResult("Error: " + err.Error()), nil
	}
	if code != http.StatusOK {
		return NewTextResult(fmt.Sprintf("Error: Omni stop HTTP %d: %s", code, omniBrief(raw))), nil
	}
	return NewTextResult("Omni local window stream stopped; the selected application was not closed."), nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// OmniTools returns the original-session computer-use tool set.  They talk to
// the local Omni engine at OMNI_ENGINE_URL (default 127.0.0.1:9022).
func OmniTools() []Tool {
	return []Tool{NewOmniWindowsTool(), NewOmniLookTool(), NewOmniActTool(),
		NewOmniTreeTool(), NewOmniElementTool(), NewOmniStopTool()}
}
