package session

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/user/mini_code/provider"
)

func testNoisePNGDataURL(t *testing.T, w, h int, seed uint32) string {
	t.Helper()
	im := image.NewRGBA(image.Rect(0, 0, w, h))
	x := seed
	if x == 0 {
		x = 1
	}
	for i := 0; i < len(im.Pix); i += 4 {
		x ^= x << 13
		x ^= x >> 17
		x ^= x << 5
		im.Pix[i] = byte(x)
		im.Pix[i+1] = byte(x >> 8)
		im.Pix[i+2] = byte(x >> 16)
		im.Pix[i+3] = 255
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, im); err != nil {
		t.Fatal(err)
	}
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(buf.Bytes())
}

func testImageToolMessage(id, dataURL string) provider.Message {
	m := provider.Message{Role: "tool", ToolCallID: id, Name: "read_image"}
	m.SetMultimodalContent([]provider.ContentPart{
		provider.NewTextPart("Tool result: read_image"),
		provider.NewTextPart("Image loaded from: shot.png"),
		provider.NewImagePart(dataURL),
	})
	return m
}

func TestFitImagesToBodyBudgetShrinksAndOffloads(t *testing.T) {
	dataURL := testNoisePNGDataURL(t, 800, 600, 7)
	var messages []provider.Message
	for i := 0; i < 6; i++ {
		messages = append(messages,
			provider.Message{Role: "assistant", ToolCalls: []provider.ToolCall{{
				ID: "c" + string(rune('a'+i)), Type: "function",
				Function: provider.FuncCall{Name: "read_image", Arguments: `{"file_path":"shot.png"}`},
			}}},
			testImageToolMessage("c"+string(rune('a'+i)), dataURL),
		)
	}
	before := estimatedRequestBytes(messages, nil)
	if before < 10<<20 {
		t.Fatalf("test images too small to exceed budget: %d bytes", before)
	}

	changed, forced, after := fitImagesToBodyBudget(messages, nil, 512<<10, true)
	if !changed || !forced {
		t.Fatalf("expected forced shrink: changed=%v forced=%v", changed, forced)
	}
	if after > 512<<10 {
		t.Fatalf("request body still above budget after fit: %d > %d", after, 512<<10)
	}
	if after >= before {
		t.Fatalf("request body did not shrink: before=%d after=%d", before, after)
	}
	// No image may remain full resolution after the budget forced a fit.
	for i := range messages {
		for _, p := range messages[i].ContentParts {
			if p.Type == "image_url" && p.ImageURL != nil {
				w, _ := testImageSize(t, p.ImageURL.URL)
				if w > 512 {
					t.Fatalf("message %d still carries a %dpx image after fit", i, w)
				}
			}
		}
	}

	// A very small budget forces offloading to text placeholders.
	changedSmall, _, afterSmall := fitImagesToBodyBudget(messages, nil, 6<<10, false)
	if !changedSmall || afterSmall > 6<<10 {
		t.Fatalf("tiny budget fit failed: changed=%v after=%d", changedSmall, afterSmall)
	}
	offloaded := 0
	for i := range messages {
		for _, p := range messages[i].ContentParts {
			if p.Type == "text" && strings.Contains(p.Text, "image omitted") {
				offloaded++
			}
		}
	}
	if offloaded == 0 {
		t.Fatal("expected at least one image to be replaced by the offload placeholder")
	}
}

func TestResumedCompactionTurnFitsLargeImageHistoryBody(t *testing.T) {
	var maxBytes int64
	var compactAccepted int32
	var rejected int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if int64(len(body)) > maxBytes {
			maxBytes = int64(len(body))
		}
		if len(body) > DefaultRequestBodyBytes {
			atomic.AddInt32(&rejected, 1)
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"error":{"message":"Failed to buffer the request body: length limit exceeded","type":"Bad Request","code":400}}`))
			return
		}
		var req capturedRequest
		_ = json.Unmarshal(body, &req)
		hasCompact := false
		for _, raw := range req.Messages {
			var m provider.Message
			_ = json.Unmarshal(raw, &m)
			if IsCompactRequest(m) {
				hasCompact = true
				break
			}
		}
		if hasCompact {
			atomic.AddInt32(&compactAccepted, 1)
			sseText(w, "## Goal\nresumed summary")
			return
		}
		sseText(w, "finished")
	}))
	defer ts.Close()

	client := newClientWithBudget(t, ts.URL, 262144, 32764)
	defer client.Close()
	loop := NewAgentLoop(client, 8, nil, testToolDefs(), nil, nil, nil, nil)
	loop.compactionOn = true

	dataURL := testNoisePNGDataURL(t, 800, 600, 11)
	history := []provider.Message{{Role: "system", Content: "SYSTEM"}}
	history = append(history, provider.Message{Role: "user", Content: "work"})
	for i := 0; i < 10; i++ {
		id := "call_" + string(rune('a'+i))
		history = append(history,
			provider.Message{Role: "assistant", ToolCalls: []provider.ToolCall{{
				ID: id, Type: "function",
				Function: provider.FuncCall{Name: "read_image", Arguments: `{"file_path":"shot.png"}`},
			}}},
			testImageToolMessage(id, dataURL),
		)
	}
	before := estimatedRequestBytes(history, testToolDefs())
	if before < 15<<20 {
		t.Fatalf("test history too small: %d bytes", before)
	}
	history = append(history, BuildCompactRequest(""))

	res, err := loop.Run(context.Background(), "SYSTEM", "继续", history)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res == nil || !res.Success {
		t.Fatalf("resumed compaction with large image history should succeed, got %+v", res)
	}
	if atomic.LoadInt32(&rejected) != 0 {
		t.Fatalf("preflight sent %d oversized requests", rejected)
	}
	if atomic.LoadInt32(&compactAccepted) == 0 {
		t.Fatal("the resumed compaction request was never accepted")
	}
	if maxBytes > DefaultRequestBodyBytes {
		t.Fatalf("max request body = %d, budget = %d", maxBytes, DefaultRequestBodyBytes)
	}
}

func TestLoopRecoversFromProviderRequestBodyLimitError(t *testing.T) {
	const serverLimit = 2 << 20
	var requests, rejected int32
	var acceptedBytes int64
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		body, _ := io.ReadAll(r.Body)
		if len(body) > serverLimit {
			atomic.AddInt32(&rejected, 1)
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"error":{"message":"Failed to buffer the request body: length limit exceeded","type":"Bad Request","param":null,"code":400}}`))
			return
		}
		acceptedBytes = int64(len(body))
		sseText(w, "recovered")
	}))
	defer ts.Close()

	client := newClientWithBudget(t, ts.URL, 262144, 32764)
	defer client.Close()
	loop := NewAgentLoop(client, 8, nil, testToolDefs(), nil, nil, nil, nil)
	loop.compactionOn = true
	// Default preflight budget is larger than the test gateway's limit, so the
	// first request is rejected by the provider and must trigger recovery.
	loop.requestBodyBudget = DefaultRequestBodyBytes

	dataURL := testNoisePNGDataURL(t, 800, 600, 19)
	history := []provider.Message{
		{Role: "system", Content: "SYSTEM"},
		{Role: "user", Content: "continue"},
	}
	for i := 0; i < 5; i++ {
		id := "call_" + string(rune('a'+i))
		history = append(history,
			provider.Message{Role: "assistant", ToolCalls: []provider.ToolCall{{
				ID: id, Type: "function",
				Function: provider.FuncCall{Name: "read_image", Arguments: `{"file_path":"shot.png"}`},
			}}},
			testImageToolMessage(id, dataURL),
		)
	}
	history = append(history, provider.Message{Role: "user", Content: "go on"})

	before := estimatedRequestBytes(history, testToolDefs())
	if before > DefaultRequestBodyBytes {
		t.Fatalf("test setup should fit the default preflight budget, got %d", before)
	}

	res, err := loop.Run(context.Background(), "SYSTEM", "continue", history)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res == nil || !res.Success {
		t.Fatalf("loop should recover from body-limit error, got %+v", res)
	}
	if atomic.LoadInt32(&rejected) == 0 {
		t.Fatal("test never exercised the provider body-limit rejection")
	}
	if atomic.LoadInt32(&requests) < 2 {
		t.Fatalf("expected a retry after shrinking, got %d requests", requests)
	}
	if acceptedBytes <= 0 || acceptedBytes > serverLimit {
		t.Fatalf("accepted request body = %d, limit = %d", acceptedBytes, serverLimit)
	}
}
