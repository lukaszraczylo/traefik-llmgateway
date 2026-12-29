package traefikllmgateway

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// newTestGatewayForLogger builds a minimal Gateway through New.
func newTestGatewayForLogger(t *testing.T) *Gateway {
	t.Helper()
	cfg := CreateConfig()
	cfg.Providers = map[string]*ProviderConfig{"openai": {Type: "openai", APIKey: "k"}}
	h, err := New(context.Background(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), cfg, "llmgw")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	gw, ok := h.(*Gateway)
	if !ok {
		t.Fatal("handler is not *Gateway")
	}
	return gw
}

// captureStderr returns what fn writes to os.Stderr.
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	origStderr := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	os.Stderr = w
	fn()
	_ = w.Close()
	os.Stderr = origStderr
	var buf bytes.Buffer
	if _, err := io.Copy(&buf, r); err != nil {
		t.Fatalf("io.Copy: %v", err)
	}
	return buf.String()
}

// TestLogAuthEvent_Failure_RateLimited: one line per authFailureLogEvery, or a flood of bad keys amplifies into
// synchronous stderr writes on the shared ingress.
func TestLogAuthEvent_Failure_RateLimited(t *testing.T) {
	gw := newTestGatewayForLogger(t)
	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	gw.auth.nowFn = clock.Now

	r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	r.RemoteAddr = "203.0.113.9:1234"

	out := captureStderr(t, func() {
		for i := 0; i < 5; i++ {
			gw.logAuthEvent(false, "", r, "")
		}
	})

	if n := strings.Count(out, "auth failed:"); n != 1 {
		t.Fatalf("auth-failed lines = %d, want exactly 1 (5 attempts within one authFailureLogEvery window), output=%q", n, out)
	}
}

func TestLogAuthEvent_Failure_LogsAgainAfterIntervalElapses(t *testing.T) {
	gw := newTestGatewayForLogger(t)
	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	gw.auth.nowFn = clock.Now

	r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	r.RemoteAddr = "203.0.113.9:1234"

	out := captureStderr(t, func() {
		gw.logAuthEvent(false, "", r, "")
		clock.Advance(authFailureLogEvery + time.Second)
		gw.logAuthEvent(false, "", r, "")
	})

	if n := strings.Count(out, "auth failed:"); n != 2 {
		t.Fatalf("auth-failed lines = %d, want exactly 2 (interval elapsed between the two attempts), output=%q", n, out)
	}
}

// TestLogAuthEvent_Success_NeverRateLimited: success needs a valid key, so its volume is bounded by real
// traffic.
func TestLogAuthEvent_Success_NeverRateLimited(t *testing.T) {
	gw := newTestGatewayForLogger(t)
	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	gw.auth.nowFn = clock.Now

	r := httptest.NewRequest("POST", "/v1/chat/completions", nil)

	out := captureStderr(t, func() {
		for i := 0; i < 5; i++ {
			gw.logAuthEvent(true, "alice", r, "")
		}
	})

	if n := strings.Count(out, "auth ok:"); n != 5 {
		t.Fatalf("auth-ok lines = %d, want 5 (success logging must never be rate-limited), output=%q", n, out)
	}
}

// TestLogAuthEvent_ThrottleEngaged_DistinctLine: past authFailureLimit the log line is "auth throttle:",
// which names a source rather than one request.
func TestLogAuthEvent_ThrottleEngaged_DistinctLine(t *testing.T) {
	gw := newTestGatewayForLogger(t)
	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	gw.auth.nowFn = clock.Now

	r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	r.RemoteAddr = "203.0.113.9:1234"
	for i := 0; i < authFailureLimit; i++ {
		gw.auth.recordAuthFailure(clientIP(r))
	}

	out := captureStderr(t, func() {
		gw.logAuthEvent(false, "", r, "")
	})

	if !strings.Contains(out, "auth throttle:") {
		t.Errorf("want an 'auth throttle:' line once the IP has crossed the limit, got %q", out)
	}
	if strings.Contains(out, "auth failed:") {
		t.Errorf("want the routine 'auth failed:' line suppressed in favor of the distinct throttle line, got %q", out)
	}
}

// TestLogAuthEvent_Failure_SuppressedCountReported: the rate-limited failure line reports how many events it
// suppressed.
func TestLogAuthEvent_Failure_SuppressedCountReported(t *testing.T) {
	gw := newTestGatewayForLogger(t)
	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	gw.auth.nowFn = clock.Now

	r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	r.RemoteAddr = "203.0.113.9:1234"

	captureStderr(t, func() {
		gw.logAuthEvent(false, "", r, "") // logged (first call on a fresh gate)
		gw.logAuthEvent(false, "", r, "") // suppressed #1
		gw.logAuthEvent(false, "", r, "") // suppressed #2
	})

	clock.Advance(authFailureLogEvery + time.Second)
	out := captureStderr(t, func() {
		gw.logAuthEvent(false, "", r, "")
	})

	if !strings.Contains(out, "2 more suppressed since last log") {
		t.Errorf("want the next line to report 2 suppressed events, got %q", out)
	}
}

func TestWarnf_WritesWarnPrefix(t *testing.T) {
	gw := newTestGatewayForLogger(t)

	out := captureStderr(t, func() {
		gw.warnf("something resolved itself: %d", 7)
	})

	if !strings.Contains(out, "llmgw[llmgw] WARN something resolved itself: 7") {
		t.Errorf("warnf output = %q, want a WARN-prefixed line", out)
	}
	if strings.Contains(out, "ERROR") {
		t.Errorf("warnf must not emit an ERROR line, got %q", out)
	}
}

// TestWarnCollisionOnce_LogsAtWarnNotError: a model id served by two providers resolves deterministically, so it
// is not an error. Overlapping catalogs would fill the boot log with ERROR lines.
func TestWarnCollisionOnce_LogsAtWarnNotError(t *testing.T) {
	gw := newTestGatewayForLogger(t)
	reg, err := newModelRegistry(map[string]providerAdapter{}, CreateConfig(), gw.errorf)
	if err != nil {
		t.Fatalf("newModelRegistry: %v", err)
	}
	reg.warn = gw.warnf

	out := captureStderr(t, func() {
		reg.warnCollisionOnce("gpt-4o", "openai", []string{"openai", "openai-audio"})
	})

	if !strings.Contains(out, "WARN model registry: model id \"gpt-4o\" is provided by multiple providers") {
		t.Errorf("collision line = %q, want it emitted at WARN", out)
	}
	if strings.Contains(out, "ERROR") {
		t.Errorf("collision line must not be an ERROR, got %q", out)
	}

	// Still logged only once per id, regardless of severity.
	second := captureStderr(t, func() {
		reg.warnCollisionOnce("gpt-4o", "openai", []string{"openai", "openai-audio"})
	})
	if second != "" {
		t.Errorf("second collision for the same id logged again: %q", second)
	}
}

// TestRegistryWarnf_FallsBackToLogWhenWarnNil: without an injected warn the line still goes to log.
func TestRegistryWarnf_FallsBackToLogWhenWarnNil(t *testing.T) {
	var got []string
	reg, err := newModelRegistry(map[string]providerAdapter{}, CreateConfig(), func(format string, args ...any) {
		got = append(got, fmt.Sprintf(format, args...))
	})
	if err != nil {
		t.Fatalf("newModelRegistry: %v", err)
	}
	if reg.warn != nil {
		t.Fatal("newModelRegistry must leave warn nil; it is injected by the caller")
	}

	reg.warnCollisionOnce("m1", "p1", []string{"p1", "p2"})

	if len(got) != 1 {
		t.Fatalf("log calls = %d, want 1 (the fallback path), got %v", len(got), got)
	}
	if !strings.Contains(got[0], `model id "m1" is provided by multiple providers`) {
		t.Errorf("fallback line = %q, want the collision message", got[0])
	}
}
