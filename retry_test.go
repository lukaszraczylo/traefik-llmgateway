package traefikllmgateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func fakeResp(status int, hdr http.Header) *http.Response {
	if hdr == nil {
		hdr = http.Header{}
	}
	return &http.Response{StatusCode: status, Header: hdr, Body: io.NopCloser(strings.NewReader("body"))}
}

// retryAfterResp builds a response with the raw Retry-After value, which may be bogus or negative.
func retryAfterResp(status int, retryAfter string) *http.Response {
	h := http.Header{}
	h.Set("Retry-After", retryAfter)
	return fakeResp(status, h)
}

// spyWait records each requested duration, does not wait, and returns true.
func spyWait(waits *[]time.Duration) func(context.Context, time.Duration) bool {
	return func(_ context.Context, d time.Duration) bool {
		*waits = append(*waits, d)
		return true
	}
}

// withoutRetryJitter makes retryJitterFn the identity for one test, so that exact backoff values can be
// asserted. It swaps a package variable: do not use it in a parallel test.
func withoutRetryJitter(t *testing.T) {
	t.Helper()
	prev := retryJitterFn
	retryJitterFn = func(d time.Duration) time.Duration { return d }
	t.Cleanup(func() { retryJitterFn = prev })
}

// callSequence returns a call func that yields results[i] on call i and counts calls.
func callSequence(calls *int32, results ...func() (*http.Response, error)) func() (*http.Response, error) {
	return func() (*http.Response, error) {
		n := int(atomic.AddInt32(calls, 1)) - 1
		if n >= len(results) {
			n = len(results) - 1
		}
		return results[n]()
	}
}

func TestIsTransient(t *testing.T) {
	tests := []struct {
		resp *http.Response
		err  error
		name string
		want bool
	}{
		{name: "503", resp: fakeResp(http.StatusServiceUnavailable, nil), want: true},
		{name: "500", resp: fakeResp(http.StatusInternalServerError, nil), want: true},
		{name: "429", resp: fakeResp(http.StatusTooManyRequests, nil), want: true},
		{name: "200", resp: fakeResp(http.StatusOK, nil), want: false},
		{name: "400", resp: fakeResp(http.StatusBadRequest, nil), want: false},
		{name: "404", resp: fakeResp(http.StatusNotFound, nil), want: false},
		{name: "network error", err: fmt.Errorf("%w: dial tcp: connection reset", errUpstream), want: true},
		{name: "context canceled", err: fmt.Errorf("%w: %w", errUpstream, context.Canceled), want: false},
		{name: "context deadline exceeded", err: fmt.Errorf("%w: %w", errUpstream, context.DeadlineExceeded), want: false},
		{name: "request build failure", err: fmt.Errorf("%w: %w: build request: %w", errUpstream, errRequestBuildFailed, errors.New("invalid method")), want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isTransient(tt.resp, tt.err); got != tt.want {
				t.Errorf("isTransient(%v, %v) = %v, want %v", tt.resp, tt.err, got, tt.want)
			}
		})
	}
}

// TestNewRetryPolicy_Disabled: the zero RetryConfig gives a disabled policy without a validation error.
func TestNewRetryPolicy_Disabled(t *testing.T) {
	p, err := newRetryPolicy(RetryConfig{})
	if err != nil {
		t.Fatalf("newRetryPolicy: %v", err)
	}
	if p == nil {
		t.Fatal("newRetryPolicy returned a nil policy for a valid (disabled) config")
	}
	if p.enabled {
		t.Error("p.enabled = true, want false for RetryConfig{}")
	}
	if p.waitFn == nil {
		t.Error("p.waitFn is nil, want a non-nil default")
	}
	if got := p.totalTries(); got != 1 {
		t.Errorf("p.totalTries() = %d, want 1 (disabled: no retry)", got)
	}
}

// TestNewRetryPolicy_Defaults: Enabled alone means 1 retry (2 tries) and 250ms backoff.
func TestNewRetryPolicy_Defaults(t *testing.T) {
	p, err := newRetryPolicy(RetryConfig{Enabled: true})
	if err != nil {
		t.Fatalf("newRetryPolicy: %v", err)
	}
	if !p.enabled {
		t.Error("p.enabled = false, want true")
	}
	if p.attempts != 1 {
		t.Errorf("p.attempts = %d, want 1 (retries after the first try)", p.attempts)
	}
	if p.backoff != 250*time.Millisecond {
		t.Errorf("p.backoff = %v, want 250ms", p.backoff)
	}
	if p.waitFn == nil {
		t.Error("p.waitFn is nil, want a non-nil default")
	}
	if got := p.totalTries(); got != 2 {
		t.Errorf("p.totalTries() = %d, want 2 (1 initial try + 1 default retry)", got)
	}
}

// Attempts counts retries after the first try, so 1..3 means up to 4 tries.
func TestNewRetryPolicy_ValidatesAttempts(t *testing.T) {
	tests := []struct {
		name    string
		wantErr bool
		attempt int
	}{
		{name: "min", attempt: 1, wantErr: false},
		{name: "max", attempt: 3, wantErr: false},
		{name: "mid", attempt: 2, wantErr: false},
		{name: "zero uses default", attempt: 0, wantErr: false},
		{name: "too high", attempt: 4, wantErr: true},
		{name: "negative", attempt: -1, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := newRetryPolicy(RetryConfig{Enabled: true, Attempts: tt.attempt})
			if (err != nil) != tt.wantErr {
				t.Errorf("newRetryPolicy(Attempts:%d): err = %v, wantErr %v", tt.attempt, err, tt.wantErr)
			}
		})
	}
}

func TestNewRetryPolicy_ValidatesBackoff(t *testing.T) {
	if _, err := newRetryPolicy(RetryConfig{Enabled: true, Backoff: "not-a-duration"}); err == nil {
		t.Fatal("newRetryPolicy: want error for unparseable backoff, got nil")
	}
	p, err := newRetryPolicy(RetryConfig{Enabled: true, Backoff: "10ms"})
	if err != nil {
		t.Fatalf("newRetryPolicy: %v", err)
	}
	if p.backoff != 10*time.Millisecond {
		t.Errorf("p.backoff = %v, want 10ms", p.backoff)
	}
}

// TestRetryPolicy_TotalTries includes the clamp for a hand-built policy with attempts 0 or less.
func TestRetryPolicy_TotalTries(t *testing.T) {
	tests := []struct {
		policy *retryPolicy
		name   string
		want   int
	}{
		{nil, "nil policy", 1},
		{&retryPolicy{enabled: false, attempts: 5}, "disabled, attempts ignored", 1},
		{&retryPolicy{enabled: true, attempts: 1}, "enabled, attempts=1 (default)", 2},
		{&retryPolicy{enabled: true, attempts: 2}, "enabled, attempts=2", 3},
		{&retryPolicy{enabled: true, attempts: 3}, "enabled, attempts=3 (max)", 4},
		{&retryPolicy{enabled: true, attempts: 0}, "enabled, attempts=0 (malformed, clamped to 1)", 2},
		{&retryPolicy{enabled: true, attempts: -5}, "enabled, attempts=-5 (malformed, clamped to 1)", 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.policy.totalTries(); got != tt.want {
				t.Errorf("totalTries() = %d, want %d", got, tt.want)
			}
		})
	}
}

// TestRetryPolicy_Do_MalformedAttempts_NeverReturnsNilNil: an out-of-range attempts value must still make one
// call, never return (nil, nil).
func TestRetryPolicy_Do_MalformedAttempts_NeverReturnsNilNil(t *testing.T) {
	var calls int32
	p := &retryPolicy{enabled: true, attempts: -1, backoff: time.Millisecond, waitFn: spyWait(&[]time.Duration{})}
	call := callSequence(&calls, func() (*http.Response, error) { return fakeResp(http.StatusServiceUnavailable, nil), nil })

	resp, err := p.do(context.Background(), call)
	if resp == nil && err == nil {
		t.Fatal("do returned (nil, nil): call() was never invoked despite a malformed attempts value")
	}
	if got := atomic.LoadInt32(&calls); got < 1 {
		t.Errorf("calls = %d, want at least 1", got)
	}
}

// TestRetryPolicy_Do_EnabledDefaults_ExactlyOneRetry: retry {enabled: true} retries once, not zero times.
func TestRetryPolicy_Do_EnabledDefaults_ExactlyOneRetry(t *testing.T) {
	p, err := newRetryPolicy(RetryConfig{Enabled: true})
	if err != nil {
		t.Fatalf("newRetryPolicy: %v", err)
	}
	var waits []time.Duration
	p.waitFn = spyWait(&waits)

	var calls int32
	call := callSequence(&calls,
		func() (*http.Response, error) { return fakeResp(http.StatusServiceUnavailable, nil), nil },
		func() (*http.Response, error) { return fakeResp(http.StatusOK, nil), nil },
	)
	resp, err := p.do(context.Background(), call)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Errorf("calls = %d, want 2 (default attempts=1 means one retry: two tries total)", got)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("resp.StatusCode = %d, want 200", resp.StatusCode)
	}
	if len(waits) != 1 {
		t.Errorf("waited %d times, want exactly 1", len(waits))
	}
}

func TestRetryPolicy_Do_EnabledDefaults_CapsAtTwoTotalTries(t *testing.T) {
	p, err := newRetryPolicy(RetryConfig{Enabled: true})
	if err != nil {
		t.Fatalf("newRetryPolicy: %v", err)
	}
	p.waitFn = spyWait(&[]time.Duration{})

	var calls int32
	call := callSequence(&calls, func() (*http.Response, error) { return fakeResp(http.StatusServiceUnavailable, nil), nil })
	resp, err := p.do(context.Background(), call)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Errorf("calls = %d, want 2 (1 initial + 1 default retry)", got)
	}
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("resp.StatusCode = %d, want 503 (last attempt's result)", resp.StatusCode)
	}
}

func TestRetryPolicy_Do_RetriesOnTransientThenSucceeds(t *testing.T) {
	withoutRetryJitter(t)
	tests := []struct {
		name      string
		first     func() (*http.Response, error)
		wantWaits []time.Duration
	}{
		{
			name:      "503 then success",
			first:     func() (*http.Response, error) { return fakeResp(http.StatusServiceUnavailable, nil), nil },
			wantWaits: []time.Duration{100 * time.Millisecond}, // backoff * 2^0
		},
		{
			name: "connection reset then success",
			first: func() (*http.Response, error) {
				return nil, fmt.Errorf("%w: dial tcp: connection reset by peer", errUpstream)
			},
			wantWaits: []time.Duration{100 * time.Millisecond},
		},
		{
			name:      "429 with Retry-After then success",
			first:     func() (*http.Response, error) { return retryAfterResp(http.StatusTooManyRequests, "1"), nil },
			wantWaits: []time.Duration{time.Second},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls int32
			var waits []time.Duration
			p := &retryPolicy{enabled: true, attempts: 1, backoff: 100 * time.Millisecond, waitFn: spyWait(&waits)}
			call := callSequence(&calls, tt.first, func() (*http.Response, error) {
				return fakeResp(http.StatusOK, nil), nil
			})

			resp, err := p.do(context.Background(), call)
			if err != nil {
				t.Fatalf("do: %v", err)
			}
			if resp.StatusCode != http.StatusOK {
				t.Errorf("resp.StatusCode = %d, want 200", resp.StatusCode)
			}
			if got := atomic.LoadInt32(&calls); got != 2 {
				t.Errorf("calls = %d, want 2 (one retry)", got)
			}
			if len(waits) != len(tt.wantWaits) || (len(waits) > 0 && waits[0] != tt.wantWaits[0]) {
				t.Errorf("waits = %v, want %v", waits, tt.wantWaits)
			}
		})
	}
}

func TestRetryPolicy_WaitBefore_RetryAfterHandling(t *testing.T) {
	p := &retryPolicy{backoff: 100 * time.Millisecond}
	backoffFallback := 100 * time.Millisecond // attempt=1: backoff * 2^0

	tests := []struct {
		resp               *http.Response
		name               string
		want               time.Duration
		wantFromRetryAfter bool
	}{
		{retryAfterResp(http.StatusTooManyRequests, "1"), "429 with qualifying Retry-After (1s, within cap)", time.Second, true},
		{retryAfterResp(http.StatusTooManyRequests, "30"), "429 with Retry-After over the 2s per-wait cap is still honoured", maxRetryAfterWait, true},
		{retryAfterResp(http.StatusTooManyRequests, "3600"), "429 with Retry-After beyond maxRetryAfterWait is clamped to it, never discarded", maxRetryAfterWait, true},
		{retryAfterResp(http.StatusTooManyRequests, "Wed, 21 Oct 2015 07:28:00 GMT"), "429 with HTTP-date Retry-After falls back to exponential backoff", backoffFallback, false},
		{retryAfterResp(http.StatusTooManyRequests, "-5"), "429 with negative Retry-After falls back to exponential backoff", backoffFallback, false},
		{fakeResp(http.StatusTooManyRequests, nil), "429 with no Retry-After header falls back to exponential backoff", backoffFallback, false},
		{retryAfterResp(http.StatusServiceUnavailable, "1"), "503 with a Retry-After header is ignored (not 429)", backoffFallback, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, fromRetryAfter := p.waitBefore(1, tt.resp)
			if got != tt.want {
				t.Errorf("waitBefore(1, ...) wait = %v, want %v", got, tt.want)
			}
			if fromRetryAfter != tt.wantFromRetryAfter {
				t.Errorf("waitBefore(1, ...) fromRetryAfter = %v, want %v", fromRetryAfter, tt.wantFromRetryAfter)
			}
		})
	}
}

func TestRetryPolicy_Do_JitterNotAppliedToRetryAfter(t *testing.T) {
	const retryAfterSeconds = "4"
	for range 32 {
		var calls int32
		var waits []time.Duration
		p := &retryPolicy{enabled: true, attempts: 1, backoff: time.Millisecond, waitFn: spyWait(&waits)}
		call := callSequence(&calls,
			func() (*http.Response, error) {
				return retryAfterResp(http.StatusTooManyRequests, retryAfterSeconds), nil
			},
			func() (*http.Response, error) { return fakeResp(http.StatusOK, nil), nil },
		)

		if _, err := p.do(context.Background(), call); err != nil {
			t.Fatalf("do: %v", err)
		}
		if len(waits) != 1 {
			t.Fatalf("waits = %v, want exactly 1", waits)
		}
		if waits[0] != 4*time.Second {
			t.Fatalf("waits[0] = %v, want exactly 4s (a Retry-After wait must never be jittered)", waits[0])
		}
	}
}

func TestRetryPolicy_Do_NonTransientStatus_NoRetry(t *testing.T) {
	var calls int32
	var waits []time.Duration
	p := &retryPolicy{enabled: true, attempts: 3, backoff: time.Millisecond, waitFn: spyWait(&waits)}
	call := callSequence(&calls, func() (*http.Response, error) { return fakeResp(http.StatusBadRequest, nil), nil })

	resp, err := p.do(context.Background(), call)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("resp.StatusCode = %d, want 400", resp.StatusCode)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("calls = %d, want 1 (no retry on non-transient status)", got)
	}
	if len(waits) != 0 {
		t.Errorf("waits = %v, want none", waits)
	}
}

func TestRetryPolicy_Do_DisabledPolicy_NoRetry(t *testing.T) {
	var calls int32
	p := &retryPolicy{enabled: false, waitFn: func(context.Context, time.Duration) bool {
		t.Error("waitFn called on a disabled policy")
		return true
	}}
	call := callSequence(&calls, func() (*http.Response, error) { return fakeResp(http.StatusServiceUnavailable, nil), nil })

	resp, err := p.do(context.Background(), call)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("resp.StatusCode = %d, want 503", resp.StatusCode)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("calls = %d, want 1 (retry disabled)", got)
	}
}

// TestRetryPolicy_Do_NilPolicy_NoRetry: adapters from the plain constructors have a nil policy.
func TestRetryPolicy_Do_NilPolicy_NoRetry(t *testing.T) {
	var calls int32
	var p *retryPolicy
	call := callSequence(&calls, func() (*http.Response, error) { return fakeResp(http.StatusServiceUnavailable, nil), nil })

	resp, err := p.do(context.Background(), call)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("resp.StatusCode = %d, want 503", resp.StatusCode)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("calls = %d, want 1 (nil policy = disabled)", got)
	}
}

func TestRetryPolicy_Do_AttemptsCap(t *testing.T) {
	withoutRetryJitter(t)
	var calls int32
	var waits []time.Duration
	p := &retryPolicy{enabled: true, attempts: 3, backoff: time.Second, waitFn: spyWait(&waits)}
	call := callSequence(&calls, func() (*http.Response, error) { return fakeResp(http.StatusServiceUnavailable, nil), nil })

	resp, err := p.do(context.Background(), call)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	if got := atomic.LoadInt32(&calls); got != 4 {
		t.Errorf("calls = %d, want 4 (1 initial + 3 retries)", got)
	}
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("resp.StatusCode = %d, want 503 (last attempt's result)", resp.StatusCode)
	}
	if len(waits) != 3 {
		t.Fatalf("waits = %v, want 3 entries (between 4 attempts)", waits)
	}
	if waits[0] != time.Second {
		t.Errorf("waits[0] = %v, want 1s (backoff * 2^0)", waits[0])
	}
	if waits[1] != 2*time.Second {
		t.Errorf("waits[1] = %v, want 2s (backoff * 2^1, at the cap)", waits[1])
	}
	if waits[2] != 2*time.Second {
		t.Errorf("waits[2] = %v, want 2s (backoff * 2^2, clamped to the cap)", waits[2])
	}
}

func TestRetryPolicy_Do_BackoffCappedAtMaxWait(t *testing.T) {
	var calls int32
	var waits []time.Duration
	p := &retryPolicy{enabled: true, attempts: 3, backoff: 2 * time.Second, waitFn: spyWait(&waits)}
	call := callSequence(&calls, func() (*http.Response, error) { return fakeResp(http.StatusServiceUnavailable, nil), nil })

	if _, err := p.do(context.Background(), call); err != nil {
		t.Fatalf("do: %v", err)
	}
	if len(waits) != 3 {
		t.Fatalf("waits = %v, want 3 entries", waits)
	}
	for i, w := range waits {
		if w > maxRetryWait {
			t.Errorf("waits[%d] = %v, exceeds cap %v", i, w, maxRetryWait)
		}
	}
}

// TestRetryPolicy_Do_JitterStaysWithinHalfToFullBackoff: equal jitter keeps each wait in [d/2, d], so requests
// that failed together do not retry in step.
func TestRetryPolicy_Do_JitterStaysWithinHalfToFullBackoff(t *testing.T) {
	const backoff = time.Second
	seen := make([]time.Duration, 0, 32)
	for range 32 {
		var calls int32
		var waits []time.Duration
		p := &retryPolicy{enabled: true, attempts: 1, backoff: backoff, waitFn: spyWait(&waits)}
		call := callSequence(&calls, func() (*http.Response, error) {
			return fakeResp(http.StatusServiceUnavailable, nil), nil
		})

		if _, err := p.do(context.Background(), call); err != nil {
			t.Fatalf("do: %v", err)
		}
		if len(waits) != 1 {
			t.Fatalf("waits = %v, want exactly 1 (attempts:1)", waits)
		}
		if waits[0] < backoff/2 || waits[0] > backoff {
			t.Fatalf("waits[0] = %v, want within [%v, %v]", waits[0], backoff/2, backoff)
		}
		seen = append(seen, waits[0])
	}

	// An identity jitter would pass the bounds, so also require spread.
	allEqual := true
	for _, w := range seen {
		if w != seen[0] {
			allEqual = false
			break
		}
	}
	if allEqual {
		t.Errorf("all %d jittered waits were identical (%v); jitter is not spreading them", len(seen), seen[0])
	}
}

// TestRetryPolicy_Do_CtxAlreadyCanceled_NoRetry: one attempt, and do returns the context error, not the
// drained and closed response, whose body would read as empty.
func TestRetryPolicy_Do_CtxAlreadyCanceled_NoRetry(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // canceled before do() ever runs

	var calls int32
	p := &retryPolicy{enabled: true, attempts: 3, backoff: 50 * time.Millisecond, waitFn: defaultWaitFn}
	call := callSequence(&calls, func() (*http.Response, error) { return fakeResp(http.StatusServiceUnavailable, nil), nil })

	resp, err := p.do(ctx, call)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want errors.Is(err, context.Canceled)", err)
	}
	if resp != nil {
		t.Errorf("resp = %v, want nil (must not return the already-drained/closed first attempt)", resp)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("calls = %d, want 1 (ctx already done, no retry)", got)
	}
}

// TestRetryPolicy_Do_CtxCanceledDuringWait_ReturnsPromptly: a 2s backoff ends with the 20ms deadline and
// returns the context error.
func TestRetryPolicy_Do_CtxCanceledDuringWait_ReturnsPromptly(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	var calls int32
	p := &retryPolicy{enabled: true, attempts: 2, backoff: 2 * time.Second, waitFn: defaultWaitFn}
	call := callSequence(&calls, func() (*http.Response, error) { return fakeResp(http.StatusServiceUnavailable, nil), nil })

	start := time.Now()
	resp, err := p.do(ctx, call)
	elapsed := time.Since(start)

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want errors.Is(err, context.DeadlineExceeded)", err)
	}
	if resp != nil {
		t.Errorf("resp = %v, want nil (must not return the already-drained/closed first attempt)", resp)
	}
	if elapsed > 500*time.Millisecond {
		t.Errorf("do took %v, want well under the 2s backoff (ctx should abort the wait promptly)", elapsed)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("calls = %d, want 1 (ctx canceled during the wait, no further attempt)", got)
	}
}

// TestRetryPolicy_Do_CtxCanceledDuringWait_ReturnsCtxErrNotDrainedResp: a wait that is aborted must not hand
// back the previous closed response, which hides the real failure.
func TestRetryPolicy_Do_CtxCanceledDuringWait_ReturnsCtxErrNotDrainedResp(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	p := &retryPolicy{enabled: true, attempts: 2, backoff: time.Millisecond, waitFn: func(waitCtx context.Context, d time.Duration) bool {
		cancel() // simulate the client disconnecting mid-wait
		<-waitCtx.Done()
		return false
	}}
	var calls int32
	call := callSequence(&calls, func() (*http.Response, error) { return fakeResp(http.StatusServiceUnavailable, nil), nil })

	resp, err := p.do(ctx, call)
	if resp != nil {
		t.Errorf("resp = %v, want nil (must not return an already-drained/closed response)", resp)
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want errors.Is(err, context.Canceled)", err)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("calls = %d, want 1 (the wait was aborted before a second attempt)", got)
	}
}

// trackingReadCloser records whether a body was read to EOF and closed.
type trackingReadCloser struct {
	io.Reader
	onClose func()
	onEOF   func()
}

func (c *trackingReadCloser) Read(p []byte) (int, error) {
	n, err := c.Reader.Read(p)
	if err == io.EOF {
		c.onEOF()
	}
	return n, err
}

func (c *trackingReadCloser) Close() error {
	c.onClose()
	return nil
}

// TestRetryPolicy_Do_ClosesFailedAttemptBody: a retried response must be drained and closed, so that the
// connection can be reused.
func TestRetryPolicy_Do_ClosesFailedAttemptBody(t *testing.T) {
	var calls int32
	var waits []time.Duration
	closed := false
	drained := false
	firstBody := &trackingReadCloser{
		Reader:  strings.NewReader("stale body"),
		onClose: func() { closed = true },
		onEOF:   func() { drained = true },
	}
	p := &retryPolicy{enabled: true, attempts: 1, backoff: time.Millisecond, waitFn: spyWait(&waits)}
	call := callSequence(&calls,
		func() (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: http.Header{}, Body: firstBody}, nil
		},
		func() (*http.Response, error) { return fakeResp(http.StatusOK, nil), nil },
	)

	if _, err := p.do(context.Background(), call); err != nil {
		t.Fatalf("do: %v", err)
	}
	if !drained {
		t.Error("failed attempt's response body was never fully drained (read to EOF)")
	}
	if !closed {
		t.Error("failed attempt's response body was never closed")
	}
}

// TestUpstreamJSON_RequestBuildFailure_NotRetried: a request that cannot be built fails the same way every time.
func TestUpstreamJSON_RequestBuildFailure_NotRetried(t *testing.T) {
	p := &retryPolicy{enabled: true, attempts: 3, backoff: time.Millisecond, waitFn: func(context.Context, time.Duration) bool {
		t.Error("waitFn called: a request-build failure must not be retried")
		return true
	}}
	client := &http.Client{}
	_, err := upstreamJSON(context.Background(), client, "IN VALID", "http://127.0.0.1:1/x", nil, nil, p, defaultRequestTimeout, "p1")
	if err == nil {
		t.Fatal("upstreamJSON: want an error for an invalid method, got nil")
	}
	if !errors.Is(err, errRequestBuildFailed) {
		t.Errorf("err = %v, want errors.Is(err, errRequestBuildFailed)", err)
	}
	if !errors.Is(err, errUpstream) {
		t.Errorf("err = %v, want it to still wrap errUpstream too", err)
	}
}

func TestBuildAdapters_WiresRetryPolicyFromConfig(t *testing.T) {
	cfg := CreateConfig()
	cfg.Providers = map[string]*ProviderConfig{"p1": {Type: "openai", APIKey: "k"}}
	cfg.Retry = RetryConfig{Enabled: true, Attempts: 2, Backoff: "50ms"}

	adapters, err := buildAdapters(cfg)
	if err != nil {
		t.Fatalf("buildAdapters: %v", err)
	}
	oa, ok := adapters["p1"].(*openaiAdapter)
	if !ok {
		t.Fatalf("adapters[%q] = %T, want *openaiAdapter", "p1", adapters["p1"])
	}
	if oa.retry == nil {
		t.Fatal("oa.retry is nil, want a wired retryPolicy")
	}
	if !oa.retry.enabled || oa.retry.attempts != 2 || oa.retry.backoff != 50*time.Millisecond {
		t.Errorf("oa.retry = %+v, want enabled=true attempts=2 backoff=50ms", oa.retry)
	}
	if got := oa.retry.totalTries(); got != 3 {
		t.Errorf("oa.retry.totalTries() = %d, want 3 (1 initial + 2 retries)", got)
	}
}

func TestBuildAdapters_InvalidRetryConfig_ReturnsError(t *testing.T) {
	cfg := CreateConfig()
	cfg.Providers = map[string]*ProviderConfig{"p1": {Type: "openai", APIKey: "k"}}
	cfg.Retry = RetryConfig{Enabled: true, Attempts: 9}

	if _, err := buildAdapters(cfg); err == nil {
		t.Fatal("buildAdapters: want error for Attempts=9, got nil")
	}
}

// TestNewGateway_RetryDisabledByDefault_Unwired: without Retry config every adapter makes one attempt.
func TestNewGateway_RetryDisabledByDefault_Unwired(t *testing.T) {
	cfg := CreateConfig()
	cfg.Providers = map[string]*ProviderConfig{"openai": {Type: "openai", APIKey: "k"}}
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})
	h, err := New(context.Background(), next, cfg, "llmgw")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	gw := h.(*Gateway)
	oa, ok := gw.adapters["openai"].(*openaiAdapter)
	if !ok {
		t.Fatalf("adapters[openai] = %T, want *openaiAdapter", gw.adapters["openai"])
	}
	if oa.retry != nil && oa.retry.enabled {
		t.Errorf("oa.retry = %+v, want disabled (Retry never configured)", oa.retry)
	}
}

// TestRetryConfig_JSONDecode_WiresIntoGateway: attempts 2 from JSON means 3 tries.
func TestRetryConfig_JSONDecode_WiresIntoGateway(t *testing.T) {
	cfg := CreateConfig()
	blob := `{"providers":{"openai":{"type":"openai","apiKey":"k"}},
	  "retry":{"enabled":true,"attempts":2,"backoff":"100ms"}}`
	if err := json.Unmarshal([]byte(blob), cfg); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !cfg.Retry.Enabled || cfg.Retry.Attempts != 2 || cfg.Retry.Backoff != "100ms" {
		t.Fatalf("decoded cfg.Retry = %+v, want {Enabled:true Attempts:2 Backoff:100ms}", cfg.Retry)
	}

	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})
	h, err := New(context.Background(), next, cfg, "llmgw")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	gw := h.(*Gateway)
	oa, ok := gw.adapters["openai"].(*openaiAdapter)
	if !ok {
		t.Fatalf("adapters[openai] = %T, want *openaiAdapter", gw.adapters["openai"])
	}
	if oa.retry == nil || !oa.retry.enabled {
		t.Fatalf("oa.retry = %+v, want an enabled policy", oa.retry)
	}
	if oa.retry.attempts != 2 {
		t.Errorf("oa.retry.attempts = %d, want 2 (retries after the first try)", oa.retry.attempts)
	}
	if got := oa.retry.totalTries(); got != 3 {
		t.Errorf("oa.retry.totalTries() = %d, want 3 (1 initial + 2 retries)", got)
	}
}

// ---- adapter wiring ----

func TestOpenAIAdapter_ChatCompletion_NonStream_RetriedOnTransientFailure(t *testing.T) {
	const okBody = `{"id":"chatcmpl-1","choices":[{"message":{"role":"assistant","content":"hi"}}],"usage":{"prompt_tokens":1,"completion_tokens":2}}`
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(okBody))
	}))
	defer srv.Close()

	a := newOpenAIAdapter("p1", srv.URL, "sk-test")
	a.retry = &retryPolicy{enabled: true, attempts: 2, backoff: time.Millisecond, waitFn: func(context.Context, time.Duration) bool { return true }}
	rec := httptest.NewRecorder()

	u, err := a.chatCompletion(context.Background(), rec, map[string]any{"model": "gpt-5", "messages": []any{}})
	if err != nil {
		t.Fatalf("chatCompletion: %v", err)
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Errorf("upstream calls = %d, want 2", got)
	}
	if rec.Code != http.StatusOK {
		t.Errorf("rec.Code = %d, want 200", rec.Code)
	}
	if rec.Body.String() != okBody {
		t.Errorf("rec.Body = %q, want %q", rec.Body.String(), okBody)
	}
	if u.prompt != 1 || u.completion != 2 {
		t.Errorf("usage = %+v, want {1 2}", u)
	}
}

func TestOpenAIAdapter_ChatCompletion_Stream_RetriedBeforeFirstChunk(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl := w.(http.Flusher)
		for _, f := range streamFrames {
			_, _ = fmt.Fprintf(w, "data: %s\n\n", f)
			fl.Flush()
		}
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		fl.Flush()
	}))
	defer srv.Close()

	a := newOpenAIAdapter("p1", srv.URL, "sk-test")
	a.retry = &retryPolicy{enabled: true, attempts: 2, backoff: time.Millisecond, waitFn: func(context.Context, time.Duration) bool { return true }}
	rec := httptest.NewRecorder()

	u, err := a.chatCompletion(context.Background(), rec, map[string]any{"model": "gpt-5", "messages": []any{}, "stream": true})
	if err != nil {
		t.Fatalf("chatCompletion: %v", err)
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Errorf("upstream calls = %d, want 2", got)
	}
	if u.prompt != 7 || u.completion != 9 {
		t.Errorf("usage = %+v, want {7 9}", u)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Hel") || !strings.Contains(body, "[DONE]") {
		t.Errorf("rec.Body = %q, want the full successful stream", body)
	}
	if strings.Count(body, "[DONE]") != 1 {
		t.Errorf("rec.Body contains %d [DONE] markers, want exactly 1 (no leaked failed-attempt output)", strings.Count(body, "[DONE]"))
	}
}

// TestOpenAIAdapter_ChatCompletion_Stream_MidDeathNotRetried: no retry after a chunk reached the client.
func TestOpenAIAdapter_ChatCompletion_Stream_MidDeathNotRetried(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl := w.(http.Flusher)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", streamFrames[0])
		fl.Flush()

		// t.Error, not t.Fatal: this handler runs on a server goroutine.
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Error("ResponseWriter does not support Hijacker")
			return
		}
		conn, _, err := hj.Hijack()
		if err != nil {
			t.Errorf("Hijack: %v", err)
			return
		}
		_ = conn.Close() // abrupt drop mid-chunked-body: client sees a read error, not a clean EOF
	}))
	defer srv.Close()

	a := newOpenAIAdapter("p1", srv.URL, "sk-test")
	a.retry = &retryPolicy{enabled: true, attempts: 3, backoff: time.Millisecond, waitFn: func(context.Context, time.Duration) bool {
		t.Error("waitFn called: a mid-stream death must not trigger a retry")
		return true
	}}
	rec := httptest.NewRecorder()

	_, err := a.chatCompletion(context.Background(), rec, map[string]any{"model": "gpt-5", "messages": []any{}, "stream": true})
	if err == nil {
		t.Fatal("chatCompletion: want an error for a connection dropped mid-stream, got nil")
	}
	if !errors.Is(err, errUpstream) {
		t.Errorf("chatCompletion err = %v, want it to wrap errUpstream", err)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("upstream calls = %d, want 1 (mid-stream death is not retried)", got)
	}
	if !strings.Contains(rec.Body.String(), "Hel") {
		t.Errorf("rec.Body = %q, want it to contain the chunk already forwarded before the drop", rec.Body.String())
	}
}

// TestRetryPolicy_Do_AttemptRecorder_FiresOncePerAttempt: ctx's attemptRecorder sees every attempt with its own
// response, for provider accounting.
func TestRetryPolicy_Do_AttemptRecorder_FiresOncePerAttempt(t *testing.T) {
	var calls int32
	p := &retryPolicy{enabled: true, attempts: 2, backoff: time.Millisecond, waitFn: spyWait(&[]time.Duration{})}
	call := callSequence(&calls,
		func() (*http.Response, error) { return fakeResp(http.StatusInternalServerError, nil), nil },
		func() (*http.Response, error) { return fakeResp(http.StatusServiceUnavailable, nil), nil },
		func() (*http.Response, error) { return fakeResp(http.StatusOK, nil), nil },
	)

	var recorded []int
	ctx := withAttemptRecorder(context.Background(), func(resp *http.Response, err error) {
		if err != nil {
			t.Fatalf("recorder got unexpected err: %v", err)
		}
		recorded = append(recorded, resp.StatusCode)
	})

	resp, err := p.do(ctx, call)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("resp.StatusCode = %d, want 200", resp.StatusCode)
	}

	want := []int{http.StatusInternalServerError, http.StatusServiceUnavailable, http.StatusOK}
	if len(recorded) != len(want) {
		t.Fatalf("recorded = %v, want %v", recorded, want)
	}
	for i, w := range want {
		if recorded[i] != w {
			t.Errorf("recorded[%d] = %d, want %d", i, recorded[i], w)
		}
	}
}

// TestRetryPolicy_Do_NoAttemptRecorderInContext_NoPanic: a ctx without withAttemptRecorder (discovery, MCP and
// A2A proxy) is fine.
func TestRetryPolicy_Do_NoAttemptRecorderInContext_NoPanic(t *testing.T) {
	p := &retryPolicy{enabled: true, attempts: 1, backoff: time.Millisecond, waitFn: spyWait(&[]time.Duration{})}
	call := func() (*http.Response, error) { return fakeResp(http.StatusOK, nil), nil }

	resp, err := p.do(context.Background(), call) // must not panic
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("resp.StatusCode = %d, want 200", resp.StatusCode)
	}
}

func TestNewRetryPolicy_RejectsNonPositiveBackoff(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		backoff string
		wantErr bool
	}{
		{name: "zero", backoff: "0s", wantErr: true},
		{name: "negative", backoff: "-1s", wantErr: true},
		{name: "positive", backoff: "1ms", wantErr: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := newRetryPolicy(RetryConfig{Enabled: true, Backoff: tt.backoff})
			if (err != nil) != tt.wantErr {
				t.Errorf("newRetryPolicy(Backoff:%q) err = %v, wantErr %v", tt.backoff, err, tt.wantErr)
			}
		})
	}
}

// TestRetryPolicy_WaitBeforeLargeBackoffCapped: a huge backoff returns the cap without overflowing.
func TestRetryPolicy_WaitBeforeLargeBackoffCapped(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		backoff time.Duration
	}{
		{name: "equal to cap", backoff: maxRetryWait},
		{name: "int64 overflow range", backoff: time.Duration(1) << 62},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			p := &retryPolicy{enabled: true, attempts: maxRetryAttempts, backoff: tt.backoff, waitFn: defaultWaitFn}
			for attempt := 1; attempt <= maxRetryAttempts; attempt++ {
				got, fromRetryAfter := p.waitBefore(attempt, nil)
				if got != maxRetryWait || fromRetryAfter {
					t.Errorf("attempt %d: waitBefore = (%v, %v), want (%v, false)", attempt, got, fromRetryAfter, maxRetryWait)
				}
			}
		})
	}
}

func TestDefaultWaitFn(t *testing.T) {
	t.Run("completes", func(t *testing.T) {
		if !defaultWaitFn(context.Background(), time.Millisecond) {
			t.Fatal("want true after the wait elapses")
		}
	})
	t.Run("cancel returns promptly", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		start := time.Now()
		if defaultWaitFn(ctx, time.Minute) {
			t.Fatal("want false on canceled ctx")
		}
		if time.Since(start) > time.Second {
			t.Fatal("canceled wait did not return promptly")
		}
	})
}
