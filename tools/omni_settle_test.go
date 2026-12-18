package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

type omniVisualFake struct {
	mu        sync.Mutex
	active    bool
	post      int
	unchanged []byte
	mid       []byte
	final     []byte
}

func (f *omniVisualFake) writeFrame(w http.ResponseWriter, seq int, token string, raw []byte) {
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("X-Omni-Snapshot-Ts", token)
	w.Header().Set("X-Omni-Snapshot-Seq", jsonInt(seq))
	w.Header().Set("X-Omni-Frame-Width", "320")
	w.Header().Set("X-Omni-Frame-Height", "240")
	w.Header().Set("X-Omni-Input-Mode", "background")
	_, _ = w.Write(raw)
}

func (f *omniVisualFake) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.URL.Path {
	case "/live/session/act":
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["snapshot_ts"] != "1000.0" {
			_, _ = w.Write([]byte(`{"ok":false,"error":"stale token"}`))
			return
		}
		f.active = true
		f.post = 0
		_, _ = w.Write([]byte(`{"ok":true,"executed":true,"dispatched":true,"action":"key","snapshot_seq":1,"action_ts":1001.0}`))
	case "/live/session/frame":
		if !f.active {
			http.Error(w, "no session", http.StatusNotFound)
			return
		}
		f.post++
		switch f.post {
		case 1:
			// Timestamp is after the action, but the browser has not redrawn yet.
			f.writeFrame(w, 2, "1001.01", f.unchanged)
		case 2:
			f.writeFrame(w, 3, "1001.05", f.unchanged)
		case 3:
			// First visibly changed frame, still mid-animation.
			f.writeFrame(w, 4, "1001.10", f.mid)
		case 4:
			// Animation advanced further.
			f.writeFrame(w, 5, "1001.15", f.final)
		case 5:
			// Consecutive frames are now equal: the screen has settled.
			f.writeFrame(w, 6, "1001.20", f.final)
		default:
			f.writeFrame(w, 7, "1001.25", bytes.Clone(f.final))
		}
	default:
		http.NotFound(w, r)
	}
}

func omniTestJPEGStage(t *testing.T, stage int) []byte {
	t.Helper()
	im := image.NewRGBA(image.Rect(0, 0, 320, 240))
	background := color.RGBA{245, 245, 245, 255}
	for y := 0; y < 240; y++ {
		for x := 0; x < 320; x++ {
			im.SetRGBA(x, y, background)
		}
	}
	if stage >= 1 {
		// Two progressively larger areas stand in for an in-progress animation;
		// both changes are far above the real one-cell threshold.
		right := 220
		if stage >= 2 {
			right = 280
		}
		for y := 60; y < 200; y++ {
			for x := 40; x < right; x++ {
				im.SetRGBA(x, y, color.RGBA{20, 20, 20, 255})
			}
		}
	}
	var b bytes.Buffer
	if err := jpeg.Encode(&b, im, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestOmniActWaitsForAnimationToSettle(t *testing.T) {
	fake := &omniVisualFake{
		unchanged: omniTestJPEGStage(t, 0),
		mid:       omniTestJPEGStage(t, 1),
		final:     omniTestJPEGStage(t, 2),
	}
	srv := httptest.NewServer(http.HandlerFunc(fake.serve))
	defer srv.Close()
	t.Setenv("OMNI_ENGINE_URL", srv.URL)

	tool := NewOmniActTool()
	res, err := tool.Execute(context.Background(), map[string]any{
		"snapshot_token": "1000.0", "action": "key", "key": "W",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.HasMultimodal() || len(res.Parts) < 1 {
		t.Fatalf("act did not return a screenshot: %#v", res)
	}
	if strings.Contains(res.Parts[0].Text, "Next snapshot token: 1001.01") {
		// A new frame whose timestamp alone was fresh returned the pre-redraw
		// screen. That was the repaint race that caused duplicate key presses.
		t.Fatalf("act accepted the visually unchanged first frame: %s", res.Parts[0].Text)
	}
	if strings.Contains(res.Parts[0].Text, "Next snapshot token: 1001.10") ||
		strings.Contains(res.Parts[0].Text, "Next snapshot token: 1001.15") {
		t.Fatalf("act returned a mid-animation frame: %s", res.Parts[0].Text)
	}
	if !strings.Contains(res.Parts[0].Text, "Next snapshot token: 1001.20") {
		t.Fatalf("act did not return the first settled frame: %s", res.Parts[0].Text)
	}
}

func TestOmniVisualChangeThresholds(t *testing.T) {
	base := omniTestJPEGStage(t, 0)
	same := omniTestJPEGStage(t, 0)
	changed := omniTestJPEGStage(t, 2)
	a, err := omniGrayJPEG(base)
	if err != nil {
		t.Fatal(err)
	}
	b, err := omniGrayJPEG(same)
	if err != nil {
		t.Fatal(err)
	}
	c, err := omniGrayJPEG(changed)
	if err != nil {
		t.Fatal(err)
	}
	if omniVisualChange(a, b) {
		t.Fatal("identical JPEG should not be a visual change")
	}
	if !omniVisualChange(a, c) {
		t.Fatal("large board change should be a visual change")
	}
}
