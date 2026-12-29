package session

import (
	"bytes"
	"encoding/base64"
	"image"
	"image/color"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"math"
	"strings"

	"github.com/user/mini_code/provider"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
)

// Tools such as Omni and read_image return image payloads inline as base64
// data URLs. Leaving every observation at its original size makes a long
// session pay for every old image again on every model call, and can push the
// serialized request body past gateway limits long before the token window is
// full. Keep the newest observations sharp and shrink older ones: they are
// still useful as visual memory, just not as the execution reference.
//
// These are unexported on purpose: image aging is a context-budget policy, not
// a generic rewrite. Only a direct call to ageHistoryImages (or the request
// body budget helpers) changes a message, so callers that need the original
// transcript can simply keep their old slice.
const (
	historyImageKeepFull = 2
	historyImageKeepWarm = 2
	historyImageWarmSide = 512
	historyImageOldSide  = 320
	historyImageJPEGQual = 72
)

type historyImageSlot struct {
	msg, part int
	limit     int
}

func isDataImagePart(part *provider.ContentPart) bool {
	return part != nil && part.Type == "image_url" && part.ImageURL != nil &&
		strings.HasPrefix(strings.ToLower(part.ImageURL.URL), "data:image/")
}

func cloneContentParts(parts []provider.ContentPart) []provider.ContentPart {
	return append([]provider.ContentPart(nil), parts...)
}

// setContentParts replaces a message's multipart payload copy-on-write. Content
// is cleared so GetText reflects the updated parts (messages loaded from the
// store keep a cached text join in Content).
func setContentParts(m *provider.Message, parts []provider.ContentPart) {
	m.ContentParts = parts
	m.Content = ""
}

// ageHistoryImages walks every tool result that carries an inline image. Images
// from the newest two tool images stay full resolution; the next two are
// resized to 512px, and every older one becomes a 320px thumbnail. The process
// is idempotent: once an image is small enough, later calls do not re-encode
// it.
//
// It returns the number of images actually rewritten. It never fails a turn
// because of a malformed image: such a part is left exactly as the tool
// returned it.
func ageHistoryImages(messages []provider.Message) int {
	var slots []historyImageSlot
	seen := 0
	for mi := len(messages) - 1; mi >= 0; mi-- {
		m := &messages[mi]
		if m.Role != "tool" {
			continue
		}
		for pi := len(m.ContentParts) - 1; pi >= 0; pi-- {
			if !isDataImagePart(&m.ContentParts[pi]) {
				continue
			}
			limit := historyImageOldSide
			switch {
			case seen < historyImageKeepFull:
				limit = 0 // untouched full-resolution observation
			case seen < historyImageKeepFull+historyImageKeepWarm:
				limit = historyImageWarmSide
			}
			slots = append(slots, historyImageSlot{msg: mi, part: pi, limit: limit})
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
		m := &messages[s.msg]
		oldURL := m.ContentParts[s.part].ImageURL.URL
		newURL, _, _, ok := shrinkImageDataURL(oldURL, s.limit)
		if !ok {
			continue
		}
		parts := cloneContentParts(m.ContentParts)
		parts[s.part].ImageURL = &provider.ImageURL{URL: newURL}
		setContentParts(m, parts)
		noteMsgs[s.msg] = true
		changed++
	}
	for mi := range noteMsgs {
		appendImageAgeNote(&messages[mi])
	}
	return changed
}

// appendImageAgeNote puts the fact that a history observation is now a
// low-resolution preview next to that image's text. The newest images
// intentionally do not get this note; they are still sharp.
func appendImageAgeNote(m *provider.Message) {
	const note = "\n[Context aging: an earlier image here was downsized to a low-resolution preview to keep the conversation within request limits. It is still useful as memory; re-read the file or take a fresh observation if full detail is needed.]"
	for i := len(m.ContentParts) - 1; i >= 0; i-- {
		if m.ContentParts[i].Type != "text" {
			continue
		}
		// An image can age from warm (512px) to small (320px) later. One
		// marker is enough; do not stack a second note for the same image.
		if strings.Contains(m.ContentParts[i].Text, "Context aging:") {
			return
		}
		parts := cloneContentParts(m.ContentParts)
		parts[i].Text = strings.TrimRight(parts[i].Text, "\n ") + note
		setContentParts(m, parts)
		return
	}
	// Defensive fallback for an image-only multipart message.
	parts := make([]provider.ContentPart, 0, len(m.ContentParts)+1)
	parts = append(parts, provider.NewTextPart(
		"Earlier tool image (low-resolution history preview).",
	))
	parts = append(parts, m.ContentParts...)
	setContentParts(m, parts)
}

func shrinkImageDataURL(dataURL string, maxSide int) (string, int, int, bool) {
	comma := strings.IndexByte(dataURL, ',')
	if comma < 0 || !strings.Contains(strings.ToLower(dataURL[:comma]), ";base64") {
		return "", 0, 0, false
	}
	payload := strings.TrimSpace(dataURL[comma+1:])
	if payload == "" {
		return "", 0, 0, false
	}
	header := base64.NewDecoder(base64.StdEncoding, strings.NewReader(payload))
	cfg, _, err := image.DecodeConfig(io.LimitReader(header, 1<<20))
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
	raw, err := base64.StdEncoding.DecodeString(payload)
	if err != nil || len(raw) == 0 {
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
	if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: historyImageJPEGQual}); err != nil {
		return "", 0, 0, false
	}
	return "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(buf.Bytes()), nw, nh, true
}
