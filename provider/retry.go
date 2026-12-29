package provider

import (
	"context"
	"errors"
	"math/rand"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// retryPolicy controls LLM request retries inside the provider. It mirrors the
// deepseek-harness llm-retry defaults: exponential backoff with jitter, capped
// delay, and provider-supplied Retry-After headers taking precedence. Waiting
// is always cancellable through the request context.
type retryPolicy struct {
	MaxRetries    int
	BaseDelay     time.Duration
	MaxDelay      time.Duration
	MaxRetryAfter time.Duration
}

const (
	defaultLLMRetries       = 3
	defaultLLMRetryBase     = 500 * time.Millisecond
	defaultLLMRetryMax      = 10 * time.Second
	defaultLLMRetryAfterMax = 60 * time.Second
)

func defaultRetryPolicy() retryPolicy {
	p := retryPolicy{
		MaxRetries:    defaultLLMRetries,
		BaseDelay:     defaultLLMRetryBase,
		MaxDelay:      defaultLLMRetryMax,
		MaxRetryAfter: defaultLLMRetryAfterMax,
	}
	if v := strings.TrimSpace(os.Getenv("MINICODE_LLM_MAX_RETRIES")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 && n <= 10 {
			p.MaxRetries = n
		}
	}
	if v := strings.TrimSpace(os.Getenv("MINICODE_LLM_RETRY_BASE_MS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 && n <= 60000 {
			p.BaseDelay = time.Duration(n) * time.Millisecond
		}
	}
	return p
}

// retryDelay decides how long to wait before the next attempt. attempt is
// zero-based. A valid Retry-After/retry-after-ms header wins over exponential
// backoff; otherwise the delay is base<<attempt capped at MaxDelay with ±10%
// jitter so concurrent clients do not retry in lockstep.
func retryDelay(attempt int, header http.Header, p retryPolicy, now time.Time) time.Duration {
	if d, ok := parseRetryAfter(header, now); ok {
		if d < 0 {
			d = 0
		}
		if p.MaxRetryAfter > 0 && d > p.MaxRetryAfter {
			d = p.MaxRetryAfter
		}
		return d
	}
	if p.BaseDelay <= 0 {
		return 0
	}
	shift := attempt
	if shift < 0 {
		shift = 0
	}
	if shift > 20 {
		shift = 20
	}
	d := p.BaseDelay << uint(shift)
	if p.MaxDelay > 0 && d > p.MaxDelay {
		d = p.MaxDelay
	}
	if d > 0 {
		// ±10% jitter keeps the expected delay predictable while avoiding
		// synchronized retries; the hard MaxDelay cap is applied afterwards so
		// jitter can never exceed the configured maximum.
		span := int64(d / 5)
		if span > 0 {
			d += time.Duration(rand.Int63n(span)) - d/10
		}
	}
	if p.MaxDelay > 0 && d > p.MaxDelay {
		d = p.MaxDelay
	}
	if d < 0 {
		d = 0
	}
	return d
}

// parseRetryAfter reads retry-after-ms first (millisecond precision used by
// OpenAI-compatible gateways), then Retry-After as seconds or HTTP-date.
func parseRetryAfter(header http.Header, now time.Time) (time.Duration, bool) {
	if header == nil {
		return 0, false
	}
	if v := strings.TrimSpace(header.Get("retry-after-ms")); v != "" {
		if ms, err := strconv.ParseFloat(v, 64); err == nil && ms >= 0 {
			return time.Duration(ms * float64(time.Millisecond)), true
		}
	}
	if v := strings.TrimSpace(header.Get("Retry-After")); v != "" {
		if secs, err := strconv.ParseFloat(v, 64); err == nil && secs >= 0 {
			return time.Duration(secs * float64(time.Second)), true
		}
		if t, err := http.ParseTime(v); err == nil {
			d := t.Sub(now)
			if d < 0 {
				d = 0
			}
			return d, true
		}
	}
	return 0, false
}

// sleepWithContext waits for d or until ctx is done, whichever comes first.
// Unlike time.Sleep it lets cancellation interrupt backoff immediately.
func sleepWithContext(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// retriesExhaustedError marks a transport failure that the provider already
// retried up to its own budget, so the outer agent loop does not multiply the
// retry count (which previously could issue up to 16 requests for one call).
type retriesExhaustedError struct{ err error }

func (e *retriesExhaustedError) Error() string { return e.err.Error() }
func (e *retriesExhaustedError) Unwrap() error { return e.err }

// IsRetriesExhausted reports whether err came from a provider that already
// exhausted its internal retry budget for a transport failure.
func IsRetriesExhausted(err error) bool {
	var target *retriesExhaustedError
	return errors.As(err, &target)
}

func exhausted(err error) error {
	if err == nil {
		return nil
	}
	if IsRetriesExhausted(err) {
		return err
	}
	return &retriesExhaustedError{err: err}
}
