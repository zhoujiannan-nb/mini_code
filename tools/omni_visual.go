package tools

import (
	"bytes"
	"image"
	"image/draw"
	"image/jpeg"
)

// Omni's post-action frame must be visibly different from the frame captured
// immediately after dispatch.  The first frame with a newer timestamp can be
// captured before the browser has handled the key/click and redrawn; using it
// makes the model think the action had no effect and press the same key again.
// A change that is still animating must also settle before being returned.
//
// The virtual action overlay is unchanged between successive post-action
// frames, so it cancels out in this comparison.  The thresholds are
// intentionally well above JPEG noise and small hover/pulse effects, but below
// a one-cell board move.
const (
	omniVisualChangeMean   = 0.08
	omniVisualChangePixels = 500
)

// omniGrayJPEG decodes a screenshot to one byte per pixel so consecutive
// frames can be compared cheaply without depending on the UI framework.
func omniGrayJPEG(raw []byte) (*image.Gray, error) {
	im, err := jpeg.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	b := im.Bounds()
	dst := image.NewGray(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(dst, dst.Bounds(), im, b.Min, draw.Src)
	return dst, nil
}

// omniVisualChange reports whether two consecutive post-action frames differ
// materially.
func omniVisualChange(previous, current *image.Gray) bool {
	if previous == nil || current == nil || previous.Bounds().Size() != current.Bounds().Size() {
		return false
	}
	if len(previous.Pix) == 0 || len(previous.Pix) != len(current.Pix) {
		return false
	}
	var sum int64
	changed := 0
	for i, old := range previous.Pix {
		d := int(old) - int(current.Pix[i])
		if d < 0 {
			d = -d
		}
		sum += int64(d)
		if d > 20 {
			changed++
		}
	}
	return float64(sum)/float64(len(previous.Pix)) >= omniVisualChangeMean ||
		changed >= omniVisualChangePixels
}
