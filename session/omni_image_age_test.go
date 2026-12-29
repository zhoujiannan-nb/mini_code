package session

import (
	"bytes"
	"encoding/base64"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"strings"
	"testing"

	"github.com/user/mini_code/provider"
	"github.com/user/mini_code/util"
)

func testJPEGDataURL(t *testing.T, w, h int, c color.Color) string {
	t.Helper()
	im := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(im, im.Bounds(), &image.Uniform{C: c}, image.Point{}, draw.Src)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, im, &jpeg.Options{Quality: 88}); err != nil {
		t.Fatal(err)
	}
	return "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(buf.Bytes())
}

func testImageSize(t *testing.T, dataURL string) (int, int) {
	t.Helper()
	comma := strings.IndexByte(dataURL, ',')
	if comma < 0 {
		t.Fatalf("not a data URL: %.80s", dataURL)
	}
	raw, err := base64.StdEncoding.DecodeString(dataURL[comma+1:])
	if err != nil {
		t.Fatal(err)
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("aged image does not decode: %v", err)
	}
	return cfg.Width, cfg.Height
}

func TestAgeHistoryImagesKeepsNewestSharp(t *testing.T) {
	var messages []provider.Message
	for i := 0; i < 6; i++ {
		m := provider.Message{Role: "tool", Name: "omni_act"}
		m.SetMultimodalContent([]provider.ContentPart{
			provider.NewTextPart("Omni action result"),
			provider.NewImagePart(testJPEGDataURL(t, 1000, 800,
				color.RGBA{uint8(20 + i*30), 100, 160, 255})),
		})
		messages = append(messages, m)
	}
	// Tool images from other tools (for example read_image) follow the same
	// aging policy: they are part of the same request-body budget.
	other := provider.Message{Role: "tool", Name: "read_image"}
	other.SetMultimodalContent([]provider.ContentPart{
		provider.NewTextPart("manual inspection"),
		provider.NewImagePart(testJPEGDataURL(t, 1000, 800, color.RGBA{200, 30, 30, 255})),
	})
	messages = append(messages, other)

	before := util.CountMessagesTokens(messages)
	// Newest two tool images stay full (read_image + omni 5), the next two
	// become warm 512px previews, and the three oldest become 320px thumbnails.
	if changed := ageHistoryImages(messages); changed != 5 {
		t.Fatalf("changed = %d, want 5 (seven tool images: keep two full, two warm, three small)", changed)
	}
	after := util.CountMessagesTokens(messages)
	if after >= before {
		t.Fatalf("aging did not reduce estimated context: before=%d after=%d", before, after)
	}

	want := [][2]int{{320, 256}, {320, 256}, {320, 256}, {512, 410}, {512, 410}, {1000, 800}, {1000, 800}}
	for i, w := range want {
		idx := len(messages[i].ContentParts) - 1
		gotW, gotH := testImageSize(t, messages[i].ContentParts[idx].ImageURL.URL)
		if gotW != w[0] || gotH != w[1] {
			t.Fatalf("image %d = %dx%d, want %dx%d", i, gotW, gotH, w[0], w[1])
		}
	}
	gotW, _ := testImageSize(t, messages[6].ContentParts[1].ImageURL.URL)
	if gotW != 1000 {
		t.Fatalf("newest read_image was resized: width %d", gotW)
	}
	if !strings.Contains(messages[0].ContentParts[0].Text, "Context aging") {
		t.Fatalf("aged message lost its preview marker: %q", messages[0].ContentParts[0].Text)
	}
	if !strings.Contains(messages[4].ContentParts[0].Text, "Context aging") {
		t.Fatalf("aged warm image lost its preview marker: %q", messages[4].ContentParts[0].Text)
	}
	if strings.Contains(messages[5].ContentParts[0].Text, "Context aging") {
		t.Fatalf("newest image should remain unannotated: %q", messages[5].ContentParts[0].Text)
	}
	if strings.Contains(messages[6].ContentParts[0].Text, "Context aging") {
		t.Fatalf("newest read_image should remain unannotated: %q", messages[6].ContentParts[0].Text)
	}

	// A second call on the same transcript must be a no-op: no repeated
	// recompression and no duplicated marker.
	beforeSecond := util.CountMessagesTokens(messages)
	changedAgain := ageHistoryImages(messages)
	if changedAgain != 0 {
		t.Fatalf("aging is not idempotent: changed %d again", changedAgain)
	}
	if util.CountMessagesTokens(messages) != beforeSecond {
		t.Fatal("idempotent aging changed the token estimate")
	}
}
