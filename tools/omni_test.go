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
	mu       sync.Mutex
	active   bool
	seq      int
	token    string
	started  map[string]any
	act      map[string]any
	actCount int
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
	for _, name := range []string{"omni_windows", "omni_look", "omni_act", "omni_stop"} {
		if !seen[name] {
			t.Fatalf("missing %s", name)
		}
	}
}
