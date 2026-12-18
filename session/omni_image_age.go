package session

import (
	"bytes"
	"encoding/base64"
	"image"
	"image/color"
	"image/jpeg"
	_ "image/png"
	"math"
	"strings"

	"github.com/user/mini_code/provider"
	"golang.org/x/image/draw"
)

// Omni keeps the current window screenshot in every tool result.  Leaving
// every screenshot at its original size makes a long computer-use session
// pay for every old frame again on every model call.  Keep the newest
// observations sharp and shrink older ones: they are still useful as visual
// memory, just not as the execution reference.
//
// These are unexported on purpose: image aging is a context-budget policy for
// Omni's own screenshots, not a generic rewrite of images returned by other
// tools.  Only a direct call to ageOmniImages changes a message, so callers
// that need the original transcript can simply keep their old slice.
const (
	omniImageKeepFull = 2
	omniImageKeepWarm = 2
	omniImageWarmSide = 512
	omniImageOldSide  = 320
	omniImageJPEGQual = 72
)

type omniImageSlot struct {
	msg, part int
	limit     int
}

// ageOmniImages walks only Omni tool results.  Images from the newest two Omni
// tool messages stay full resolution; the next two are resized to 512px, and
// every older Omni screenshot becomes a 320px thumbnail.  The process is
// idempotent: once an image is small enough, later calls do not re-encode it.
//
// It returns the number of images actually rewritten.  It never fails a turn
// because of a malformed image: such a part is left exactly as the tool
// returned it.
func ageOmniImages(messages []provider.Message) int {
	var slots []omniImageSlot
	seen := 0
	for mi := len(messages) - 1; mi >= 0; mi-- {
		m := &messages[mi]
		if m.Role != "tool" || !strings.HasPrefix(m.Name, "omni_") {
			continue
		}
		for pi := len(m.ContentParts) - 1; pi >= 0; pi-- {
			part := &m.ContentParts[pi]
			if part.Type != "image_url" || part.ImageURL == nil ||
				!strings.HasPrefix(strings.ToLower(part.ImageURL.URL), "data:image/") {
				continue
			}
			limit := omniImageOldSide
			switch {
			case seen < omniImageKeepFull:
				limit = 0 // untouched full-resolution observation
			case seen < omniImageKeepFull+omniImageKeepWarm:
				limit = omniImageWarmSide
			}
			slots = append(slots, omniImageSlot{msg: mi, part: pi, limit: limit})
			seen++
		}
	}

	changed := 0
	noteMsgs := make(map[int]bool)
	for i := len(slots) - 1; i >= 0; i-- { // oldest first: deterministic notes
		s := slots[i]
		if s.limit <= 0 {
			continue
		}
		part := &messages[s.msg].ContentParts[s.part]
		newURL, _, _, ok := shrinkImageDataURL(part.ImageURL.URL, s.limit)
		if !ok {
			continue
		}
		part.ImageURL = &provider.ImageURL{URL: newURL}
		noteMsgs[s.msg] = true
		changed++
	}
	for mi := range noteMsgs {
		appendOmniImageAgeNote(&messages[mi])
	}
	return changed
}

// appendOmniImageAgeNote puts the fact that a history screenshot is now a
// preview next to that screenshot's text.  The newest images intentionally
// do not get this note; they are still the authoritative current frame.
func appendOmniImageAgeNote(m *provider.Message) {
	const note = "\n[Context aging: an earlier screenshot here is a low-resolution history preview. It is still useful as memory, but the newest screenshot in the conversation is the execution reference.]"
	for i := len(m.ContentParts) - 1; i >= 0; i-- {
		if m.ContentParts[i].Type != "text" {
			continue
		}
		// An image can age from warm (512px) to small (320px) later.  One
		// marker is enough; do not stack a second note for the same image.
		if strings.Contains(m.ContentParts[i].Text, "Context aging:") {
			return
		}
		m.ContentParts[i].Text = strings.TrimRight(m.ContentParts[i].Text, "\n ") + note
		return
	}
	// Defensive fallback for an image-only multipart message.
	m.ContentParts = append([]provider.ContentPart{provider.NewTextPart(
		"Earlier Omni screenshot (low-resolution history preview; the newest screenshot is authoritative).",
	)}, m.ContentParts...)
}

func shrinkImageDataURL(dataURL string, maxSide int) (string, int, int, bool) {
	comma := strings.IndexByte(dataURL, ',')
	if comma < 0 || !strings.Contains(strings.ToLower(dataURL[:comma]), ";base64") {
		return "", 0, 0, false
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(dataURL[comma+1:]))
	if err != nil || len(raw) == 0 {
		return "", 0, 0, false
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil || cfg.Width < 1 || cfg.Height < 1 {
		return "", 0, 0, false
	}
	long := cfg.Width
	if cfg.Height > long {
		long = cfg.Height
	}
	if long <= maxSide {
		return "", 0, 0, false
	}
	src, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return "", 0, 0, false
	}
	scale := float64(maxSide) / float64(long)
	nw := max(1, int(math.Round(float64(cfg.Width)*scale)))
	nh := max(1, int(math.Round(float64(cfg.Height)*scale)))
	dst := image.NewRGBA(image.Rect(0, 0, nw, nh))
	// Preserve the look of an opaque screenshot; transparent PNG pixels get a
	// white backdrop instead of turning black in JPEG.
	draw.Draw(dst, dst.Bounds(), &image.Uniform{C: color.White}, image.Point{}, draw.Src)
	draw.CatmullRom.Scale(dst, dst.Bounds(), src, src.Bounds(), draw.Over, nil)

	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: omniImageJPEGQual}); err != nil {
		return "", 0, 0, false
	}
	return "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(buf.Bytes()), nw, nh, true
}
