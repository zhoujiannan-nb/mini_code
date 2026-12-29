package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	cases := []struct {
		name   string
		header map[string]string
		want   time.Duration
		ok     bool
	}{
		{"milliseconds", map[string]string{"retry-after-ms": "125"}, 125 * time.Millisecond, true},
		{"seconds", map[string]string{"Retry-After": "3"}, 3 * time.Second, true},
		{"fractional seconds", map[string]string{"Retry-After": "0.5"}, 500 * time.Millisecond, true},
		{"http date", map[string]string{"Retry-After": now.Add(7 * time.Second).Format(http.TimeFormat)}, 7 * time.Second, true},
		{"past date clamps to zero", map[string]string{"Retry-After": now.Add(-7 * time.Second).Format(http.TimeFormat)}, 0, true},
		{"milliseconds win over seconds", map[string]string{"retry-after-ms": "50", "Retry-After": "9"}, 50 * time.Millisecond, true},
		{"invalid", map[string]string{"Retry-After": "soon"}, 0, false},
		{"missing", nil, 0, false},
	}
	for _, c := range cases {
		h := http.Header{}
		for k, v := range c.header {
			h.Set(k, v)
		}
		got, ok := parseRetryAfter(h, now)
		if ok != c.ok || got != c.want {
			t.Errorf("%s: parseRetryAfter = (%v,%v), want (%v,%v)", c.name, got, ok, c.want, c.ok)
		}
	}
}

func TestRetryDelayHonorsRetryAfterAndBoundsBackoff(t *testing.T) {
	p := retryPolicy{MaxRetries: 3, BaseDelay: 500 * time.Millisecond, MaxDelay: 10 * time.Second, MaxRetryAfter: 60 * time.Second}
	now := time.Unix(1000, 0)
	h := http.Header{}
	h.Set("Retry-After", "2")
	if d := retryDelay(0, h, p, now); d != 2*time.Second {
		t.Fatalf("Retry-After delay = %v, want 2s", d)
	}
	h.Set("Retry-After", "999")
	if d := retryDelay(0, h, p, now); d != 60*time.Second {
		t.Fatalf("oversized Retry-After = %v, want cap 60s", d)
	}

	for attempt, base := range []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second} {
		for i := 0; i < 20; i++ {
			d := retryDelay(attempt, nil, p, now)
			lo, hi := base-base/10, base+base/10
			if d < lo || d > hi {
				t.Fatalf("attempt %d delay %v outside ±10%% of %v", attempt, d, base)
			}
		}
	}
	if d := retryDelay(10, nil, p, now); d < 9*time.Second || d > 10*time.Second {
		t.Fatalf("capped delay = %v, want around 10s", d)
	}
}

func TestChatRetriesTransientAndHonorsRetryAfter(t *testing.T) {
	t.Setenv("MINICODE_LLM_MAX_RETRIES", "2")
	t.Setenv("MINICODE_LLM_RETRY_BASE_MS", "1")
	var calls atomic.Int32
	srv, mc := newTestStreamServer(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			w.Header().Set("retry-after-ms", "60")
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"error":{"message":"slow down"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	})
	defer srv.Close()

	start := time.Now()
	resp, err := mc.Chat(context.Background(), []Message{{Role: "user", Content: "hi"}}, nil)
	elapsed := time.Since(start)
	if err != nil || resp == nil || resp.Content != "ok" {
		t.Fatalf("Chat = %+v, err=%v", resp, err)
	}
	if calls.Load() != 2 {
		t.Fatalf("calls = %d, want 2", calls.Load())
	}
	if elapsed < 50*time.Millisecond {
		t.Fatalf("retry did not honor retry-after-ms=60 (elapsed %v)", elapsed)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("retry waited too long: %v", elapsed)
	}
}

func TestChatStreamBackoffIsContextAware(t *testing.T) {
	t.Setenv("MINICODE_LLM_MAX_RETRIES", "3")
	var calls atomic.Int32
	srv, mc := newTestStreamServer(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "10")
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprint(w, `{"error":{"message":"overloaded"}}`)
	})
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := mc.ChatStream(ctx, []Message{{Role: "user", Content: "hi"}}, nil, nil)
	elapsed := time.Since(start)
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ChatStream error = %v, want context deadline exceeded", err)
	}
	if elapsed > time.Second {
		t.Fatalf("backoff ignored cancellation: waited %v", elapsed)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1 (no retry after deadline)", calls.Load())
	}
}

func TestChatNonRetryableStatusIsNotRetried(t *testing.T) {
	t.Setenv("MINICODE_LLM_MAX_RETRIES", "3")
	t.Setenv("MINICODE_LLM_RETRY_BASE_MS", "1")
	var calls atomic.Int32
	srv, mc := newTestStreamServer(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"error":{"message":"bad key"}}`)
	})
	defer srv.Close()

	resp, err := mc.ChatStream(context.Background(), []Message{{Role: "user", Content: "hi"}}, nil, nil)
	if err != nil {
		t.Fatalf("unexpected transport error: %v", err)
	}
	if resp == nil || !strings.Contains(resp.Error, "401") {
		t.Fatalf("resp = %+v, want 401 API error", resp)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1", calls.Load())
	}
}

func TestProviderMarksExhaustedTransportRetries(t *testing.T) {
	t.Setenv("MINICODE_LLM_MAX_RETRIES", "1")
	t.Setenv("MINICODE_LLM_RETRY_BASE_MS", "1")
	mc := &ModelClient{
		provider:   NewVLLMProvider("http://127.0.0.1:1", "test-key", "test-model", 8192, 32768, 0.7, 1.0, "", ""),
		httpClient: &http.Client{Timeout: 2 * time.Second},
	}
	_, err := mc.ChatStream(context.Background(), []Message{{Role: "user", Content: "hi"}}, nil, nil)
	if err == nil {
		t.Fatal("expected transport error")
	}
	if !IsRetriesExhausted(err) {
		t.Fatalf("error %v is not marked as exhausted", err)
	}
}
