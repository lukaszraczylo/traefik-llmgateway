package traefikllmgateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	fbTimeout = 200 * time.Millisecond
	fbSlow    = 3 * time.Second

	fbChunk = "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"delta\":{\"content\":\"Hi\"}}]}\n\n"
	fbDone  = "data: [DONE]\n\n"
)

type fbMode int

const (
	fbSlowJSON fbMode = iota
	fbHeadersThenPingThenStall
	fbEventThenStall
)

// fbBackend answers per mode, always unblocking when the request is canceled so the server can close.
func fbBackend(mode fbMode, delay time.Duration) *routerBackend {
	b := &routerBackend{}
	b.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&b.calls, 1)
		_, _ = io.Copy(io.Discard, r.Body) // lets the server notice a closed connection
		wait := func() bool {
			select {
			case <-time.After(delay):
				return true
			case <-r.Context().Done():
				return false
			}
		}
		switch mode {
		case fbSlowJSON:
			if !wait() {
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(successRespBody))
		case fbHeadersThenPingThenStall:
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(": keep-alive\n\n"))
			w.(http.Flusher).Flush()
			if !wait() {
				return
			}
			_, _ = w.Write([]byte(fbChunk + fbDone))
		case fbEventThenStall:
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(fbChunk))
			w.(http.Flusher).Flush()
			if !wait() {
				return
			}
			_, _ = w.Write([]byte(fbDone))
		}
	}))
	return b
}

// fbGateway wires a router over alpha, beta, gamma with the first-byte deadline set on the compiled router,
// bypassing the 1s config floor so tests stay fast.
func fbGateway(t *testing.T, alpha, beta, gamma *routerBackend, d time.Duration) (http.Handler, *Gateway) {
	t.Helper()
	cfg := routerTestConfig(alpha, beta, gamma, threeTiers())
	cfg.Metrics = &MetricsConfig{Enabled: true}
	h, gw := buildRouterGateway(t, cfg)
	gw.registry.routers[routerName].firstByte = d
	return h, gw
}

func TestFirstByte_SlowNonStreamEscalatesToNextCandidate(t *testing.T) {
	a := fbBackend(fbSlowJSON, fbSlow)
	b := newRouterBackend(200, successRespBody)
	c := newRouterBackend(200, successRespBody)
	defer closeBackends(a, b, c)
	h, gw := fbGateway(t, a, b, c, fbTimeout)

	start := time.Now()
	rec := routerChat(t, h, routerName, "hi", nil)
	elapsed := time.Since(start)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "t1", rec.Header().Get("X-Llmgw-Router-Tier"))
	assert.Equal(t, "beta/b1", rec.Header().Get("X-Llmgw-Routed-Model"))
	assert.Less(t, elapsed, fbSlow/2, "served by the second candidate well before the slow upstream would answer")
	assert.GreaterOrEqual(t, elapsed, fbTimeout)
	assert.Equal(t, int64(1), a.count())
	assert.Equal(t, int64(1), b.count())
	assert.Equal(t, int64(1), outcomeCount(gw, routerOutcomeSlow), "the request counts under the slow outcome")
	reqs, escs := gw.routerStats.snapshot()
	assert.NotEmpty(t, reqs)
	var crossed int64
	for k, v := range escs {
		if k.from == "t0" && k.to == "t1" {
			crossed += v
		}
	}
	assert.Equal(t, int64(1), crossed, "crossing tiers on a slow attempt counts as an escalation")
}

func TestFirstByte_SlowStreamWithHeadersAndComments(t *testing.T) {
	a := fbBackend(fbHeadersThenPingThenStall, fbSlow)
	b := newRouterBackend(200, successRespBody)
	c := newRouterBackend(200, successRespBody)
	defer closeBackends(a, b, c)
	h, gw := fbGateway(t, a, b, c, fbTimeout)

	start := time.Now()
	rec := routerChat(t, h, routerName, "hi", map[string]any{"stream": true})
	elapsed := time.Since(start)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "beta/b1", rec.Header().Get("X-Llmgw-Routed-Model"), "headers and a comment line are not a first data event")
	assert.Less(t, elapsed, fbSlow/2)
	assert.Equal(t, int64(1), outcomeCount(gw, routerOutcomeSlow))
}

func TestFirstByte_BytesWrittenNoEscalation(t *testing.T) {
	a := fbBackend(fbEventThenStall, 4*fbTimeout)
	b := newRouterBackend(200, successRespBody)
	c := newRouterBackend(200, successRespBody)
	defer closeBackends(a, b, c)
	h, gw := fbGateway(t, a, b, c, fbTimeout)

	rec := routerChat(t, h, routerName, "hi", map[string]any{"stream": true})

	require.Equal(t, http.StatusOK, rec.Code)
	body := rec.Body.String()
	assert.True(t, strings.HasPrefix(body, fbChunk), body)
	assert.True(t, strings.Contains(body, "[DONE]"), "the stream finished on its own tier after the first event")
	assert.Equal(t, int64(0), b.count()+c.count())
	assert.Equal(t, "alpha/a1", rec.Header().Get("X-Llmgw-Routed-Model"))
	assert.Zero(t, outcomeCount(gw, routerOutcomeSlow), "the deadline is over once the first event arrived")
}

func TestFirstByte_OffIsUnchanged(t *testing.T) {
	a := fbBackend(fbSlowJSON, 4*fbTimeout)
	b := newRouterBackend(200, successRespBody)
	c := newRouterBackend(200, successRespBody)
	defer closeBackends(a, b, c)
	h, gw := fbGateway(t, a, b, c, 0)

	rec := routerChat(t, h, routerName, "hi", nil)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "alpha/a1", rec.Header().Get("X-Llmgw-Routed-Model"))
	assert.Equal(t, int64(0), b.count())
	assert.Zero(t, outcomeCount(gw, routerOutcomeSlow))
	assert.Equal(t, int64(1), outcomeCount(gw, routerOutcomeOK))
}

func TestFirstByte_NotAppliedToDirectRequests(t *testing.T) {
	a := fbBackend(fbSlowJSON, 4*fbTimeout)
	b := newRouterBackend(200, successRespBody)
	c := newRouterBackend(200, successRespBody)
	defer closeBackends(a, b, c)
	h, _ := fbGateway(t, a, b, c, fbTimeout)

	rec := routerChat(t, h, "alpha/a1", "hi", nil)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, int64(1), a.count())
	assert.Equal(t, int64(0), b.count())
}

func TestFirstByte_AllCandidatesSlowReturns504(t *testing.T) {
	a := fbBackend(fbSlowJSON, fbSlow)
	b := fbBackend(fbSlowJSON, fbSlow)
	c := fbBackend(fbSlowJSON, fbSlow)
	defer closeBackends(a, b, c)
	h, gw := fbGateway(t, a, b, c, fbTimeout)

	start := time.Now()
	rec := routerChat(t, h, routerName, "hi", nil)
	elapsed := time.Since(start)

	require.Equal(t, http.StatusGatewayTimeout, rec.Code, rec.Body.String())
	assert.Less(t, elapsed, 3*fbTimeout+fbTimeout, "one deadline per candidate, not the upstream's own delay")
	assert.GreaterOrEqual(t, elapsed, 3*fbTimeout)
	var env struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
	assert.Equal(t, "timeout_error", env.Error.Type)
	assert.Contains(t, env.Error.Message, "did not start responding in time")
	assert.Equal(t, int64(3), a.count()+b.count()+c.count())
	assert.Equal(t, int64(1), outcomeCount(gw, routerOutcomeSlow))
}

func TestFirstByte_AllCandidatesSlowAnthropicShape(t *testing.T) {
	a := fbBackend(fbSlowJSON, fbSlow)
	b := fbBackend(fbSlowJSON, fbSlow)
	c := fbBackend(fbSlowJSON, fbSlow)
	defer closeBackends(a, b, c)
	h, _ := fbGateway(t, a, b, c, fbTimeout)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, newUnifiedRequest(t, http.MethodPost, "/v1/messages", "sk-alice", map[string]any{
		"model": routerName, "max_tokens": 16,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}))

	require.Equal(t, http.StatusGatewayTimeout, rec.Code, rec.Body.String())
	var env struct {
		Type  string `json:"type"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
	assert.Equal(t, "error", env.Type)
	assert.Equal(t, "timeout_error", env.Error.Type)
	assert.Contains(t, env.Error.Message, "did not start responding in time")
}

func TestFirstByte_AttemptDeadlineDoesNotCancelClient(t *testing.T) {
	a := fbBackend(fbSlowJSON, fbSlow)
	b := newRouterBackend(200, successRespBody)
	c := newRouterBackend(200, successRespBody)
	defer closeBackends(a, b, c)
	h, _ := fbGateway(t, a, b, c, fbTimeout)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := newUnifiedRequest(t, http.MethodPost, "/v1/chat/completions", "sk-alice", map[string]any{
		"model": routerName, "messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}).WithContext(ctx)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.NoError(t, ctx.Err(), "the attempt deadline cancels the attempt only")
}

func TestFirstByte_NoGoroutineLeak(t *testing.T) {
	a := fbBackend(fbSlowJSON, fbSlow)
	b := newRouterBackend(200, successRespBody)
	c := newRouterBackend(200, successRespBody)
	defer closeBackends(a, b, c)
	// Long enough that a healthy upstream answers in time on a loaded race build.
	h, _ := fbGateway(t, a, b, c, fbTimeout)

	for i := 0; i < 2; i++ {
		require.Equal(t, http.StatusOK, routerChat(t, h, routerName, "hi", nil).Code)
	}
	settle := func() int {
		deadline := time.Now().Add(3 * time.Second)
		n := runtime.NumGoroutine()
		for time.Now().Before(deadline) {
			time.Sleep(50 * time.Millisecond)
			if m := runtime.NumGoroutine(); m < n {
				n = m
			} else {
				break
			}
		}
		return n
	}
	before := settle()
	const rounds = 20
	for i := 0; i < rounds; i++ {
		require.Equal(t, http.StatusOK, routerChat(t, h, routerName, "hi", nil).Code)
	}
	after := settle()
	assert.Less(t, after-before, rounds/2, "goroutines grew from %d to %d over %d slow attempts", before, after, rounds)
}

func TestFirstByte_TimeoutErrorIsFailoverEligible(t *testing.T) {
	var err error = &firstByteTimeoutError{provider: "alpha", timeout: time.Second}
	assert.True(t, failoverEligible(err))
	assert.True(t, routerEscalatable(err, true))
	success, record := requestHealthOutcome(err)
	assert.False(t, success, "a slow attempt counts as a failure, like a stalled body")
	assert.True(t, record)
	assert.Contains(t, err.Error(), "alpha")
	assert.True(t, isFirstByteTimeout(err))
	assert.False(t, isFirstByteTimeout(context.Canceled))
	assert.False(t, isFirstByteTimeout(nil))
}

func TestSSEDataDetector(t *testing.T) {
	tests := []struct {
		name   string
		chunks []string
		want   bool
	}{
		{name: "comment only", chunks: []string{": ping\n\n"}},
		{name: "event line only", chunks: []string{"event: message_start\n"}},
		{name: "data line", chunks: []string{"data: {}\n\n"}, want: true},
		{name: "data after comment", chunks: []string{": ping\n\ndata: x\n\n"}, want: true},
		{name: "data after event line", chunks: []string{"event: m\ndata: x\n"}, want: true},
		{name: "split across reads", chunks: []string{"da", "ta", ": x"}, want: true},
		{name: "data inside a comment", chunks: []string{": data: x\n"}},
		{name: "data inside another field", chunks: []string{"id: data:1\n"}},
		{name: "crlf lines", chunks: []string{": a\r\ndata: x\r\n"}, want: true},
		{name: "byte order mark", chunks: []string{"\xef\xbb\xbfdata: x\n"}, want: true},
		{name: "empty", chunks: []string{""}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var d sseDataDetector
			got := false
			for _, c := range tt.chunks {
				if d.feed([]byte(c)) {
					got = true
				}
			}
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestFirstByteGuard(t *testing.T) {
	t.Run("fires and cancels when never satisfied", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		g := newFirstByteGuard(cancel, 20*time.Millisecond)
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
			t.Fatal("guard did not cancel the attempt")
		}
		assert.True(t, g.timedOut())
		assert.False(t, g.satisfy(), "a byte after the deadline does not count")
	})
	t.Run("satisfied before the deadline never fires", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		g := newFirstByteGuard(cancel, 20*time.Millisecond)
		assert.True(t, g.satisfy())
		time.Sleep(60 * time.Millisecond)
		assert.NoError(t, ctx.Err())
		assert.False(t, g.timedOut())
		assert.True(t, g.satisfy(), "satisfy is idempotent")
	})
	t.Run("stop disarms", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		g := newFirstByteGuard(cancel, 20*time.Millisecond)
		g.stop()
		time.Sleep(60 * time.Millisecond)
		assert.NoError(t, ctx.Err())
		assert.False(t, g.timedOut())
	})
	t.Run("nil guard is inert", func(t *testing.T) {
		var g *firstByteGuard
		assert.True(t, g.satisfy())
		assert.False(t, g.timedOut())
		g.stop()
	})
}

func TestFirstByteTimeoutConfig(t *testing.T) {
	build := func(raw string, mutate func(*Config)) error {
		a, b, c := newRouterBackend(200, "{}"), newRouterBackend(200, "{}"), newRouterBackend(200, "{}")
		defer closeBackends(a, b, c)
		cfg := routerTestConfig(a, b, c, threeTiers())
		cfg.SmartRouters[routerName].FirstByteTimeout = raw
		if mutate != nil {
			mutate(cfg)
		}
		_, err := New(context.Background(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), cfg, "llmgw")
		return err
	}
	assert.NoError(t, build("", nil))
	assert.NoError(t, build("1s", nil))
	assert.NoError(t, build("40s", nil))
	for _, bad := range []string{"500ms", "0s", "-5s", "soon", "40"} {
		err := build(bad, nil)
		require.Error(t, err, bad)
		assert.Contains(t, err.Error(), "firstByteTimeout", bad)
	}
	err := build("40s", func(c *Config) { c.Providers["alpha"].RequestTimeout = "30s" })
	require.Error(t, err)
	assert.Contains(t, err.Error(), "requestTimeout")
	assert.NoError(t, build("20s", func(c *Config) { c.Providers["alpha"].RequestTimeout = "30s" }))
	assert.NoError(t, build("40s", func(c *Config) {
		c.Providers["zeta"] = &ProviderConfig{Type: "openai", BaseURL: "http://127.0.0.1:1", APIKey: "k", Models: []string{"z"}, RequestTimeout: "5s"}
	}),
		"a provider the router does not use does not bound the deadline")
}

func TestFirstByteTimeoutShownInAdminRouterView(t *testing.T) {
	a, b, c := newRouterBackend(200, "{}"), newRouterBackend(200, "{}"), newRouterBackend(200, "{}")
	defer closeBackends(a, b, c)
	cfg := routerTestConfig(a, b, c, threeTiers())
	cfg.SmartRouters[routerName].FirstByteTimeout = "40s"
	_, gw := buildRouterGateway(t, cfg)

	views := gw.buildAdminRouterViews()
	require.Len(t, views, 1)
	assert.Equal(t, "40s", views[0].FirstByteTimeout)
	raw, err := json.Marshal(views[0])
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"firstByteTimeout":"40s"`)
}

func TestFirstByte_RetriedErrorBodyDoesNotDisarm(t *testing.T) {
	a := &routerBackend{}
	a.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if atomic.AddInt64(&a.calls, 1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"busy"}`))
			return
		}
		select {
		case <-time.After(fbSlow):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(successRespBody))
		case <-r.Context().Done():
		}
	}))
	b := newRouterBackend(200, successRespBody)
	c := newRouterBackend(200, successRespBody)
	defer closeBackends(a, b, c)
	cfg := routerTestConfig(a, b, c, threeTiers())
	cfg.Retry = RetryConfig{Enabled: true, Backoff: "1ms"}
	h, gw := buildRouterGateway(t, cfg)
	gw.registry.routers[routerName].firstByte = time.Second

	start := time.Now()
	rec := routerChat(t, h, routerName, "hi", nil)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "beta/b1", rec.Header().Get("X-Llmgw-Routed-Model"))
	assert.Less(t, time.Since(start), fbSlow)
	assert.Equal(t, int64(2), a.count(), "the 503 was retried")
}

const tfMidKeyword = "mid-ask"

// tfGateway wires the "auto" router with the first-byte deadline and timeoutFallback set on the compiled router,
// bypassing the 1s config floor so tests stay fast.
func tfGateway(t *testing.T, a, b, c *routerBackend, mut func(*Config)) (http.Handler, *Gateway) {
	t.Helper()
	cfg := routerTestConfig(a, b, c, threeTiers())
	cfg.Metrics = &MetricsConfig{Enabled: true}
	if mut != nil {
		mut(cfg)
	}
	h, gw := buildRouterGateway(t, cfg)
	rt := gw.registry.routers[routerName]
	rt.firstByte = fbTimeout
	rt.timeoutFallback = true
	return h, gw
}

func fallbackOutcomes(gw *Gateway) int64 {
	_, outs := gw.routerStats.extraSnapshot()
	var n int64
	for k, v := range outs {
		if k.reason == routerReasonFallback {
			n += v
		}
	}
	return n
}

func fallbackEvents(gw *Gateway) []gatewayEvent {
	var out []gatewayEvent
	for _, ev := range gw.events.ring.snapshot(eventRingCap) {
		if ev.Kind == eventKindRouterTimeoutFallback {
			out = append(out, ev)
		}
	}
	return out
}

func TestTimeoutFallback_TopTierSlowServedByMid(t *testing.T) {
	a := newRouterBackend(200, successRespBody)
	b := newRouterBackend(200, successRespBody)
	c := fbBackend(fbSlowJSON, fbSlow)
	defer closeBackends(a, b, c)
	h, gw := tfGateway(t, a, b, c, nil)

	start := time.Now()
	rec := routerChat(t, h, routerName, routerKeyword, nil)
	elapsed := time.Since(start)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "beta/b1", rec.Header().Get(headerRoutedModel))
	assert.Equal(t, "t1", rec.Header().Get(headerRouterTier))
	assert.Equal(t, "t2", rec.Header().Get(headerRouterDowngraded), "the header names the tier the request fell back from")
	assert.Less(t, elapsed, fbSlow/2)
	assert.Equal(t, int64(1), c.count())
	assert.Equal(t, int64(1), b.count())
	assert.Equal(t, int64(0), a.count(), "only the tier directly below is tried")
	assert.Equal(t, int64(1), fallbackOutcomes(gw), "the request counts under the fallback reason")
	assert.Equal(t, int64(1), outcomeCount(gw, routerOutcomeSlow))
	_, escs := gw.routerStats.snapshot()
	assert.Empty(t, escs, "a step down is not an escalation")
	evs := fallbackEvents(gw)
	require.Len(t, evs, 1)
	assert.Equal(t, "beta/b1", evs[0].Model)
	assert.Contains(t, evs[0].Message, `"t2"`)
	assert.Contains(t, evs[0].Message, `"t1"`)
}

func TestTimeoutFallback_OffKeeps504(t *testing.T) {
	a := newRouterBackend(200, successRespBody)
	b := newRouterBackend(200, successRespBody)
	c := fbBackend(fbSlowJSON, fbSlow)
	defer closeBackends(a, b, c)
	h, gw := tfGateway(t, a, b, c, nil)
	gw.registry.routers[routerName].timeoutFallback = false

	rec := routerChat(t, h, routerName, routerKeyword, nil)

	require.Equal(t, http.StatusGatewayTimeout, rec.Code, rec.Body.String())
	assert.Empty(t, rec.Header().Get(headerRouterDowngraded))
	assert.Equal(t, int64(0), a.count()+b.count())
	assert.Zero(t, fallbackOutcomes(gw))
	assert.Empty(t, fallbackEvents(gw))
}

func TestTimeoutFallback_ExtraAttemptKeepsDeadlineThen504(t *testing.T) {
	a := newRouterBackend(200, successRespBody)
	b := fbBackend(fbSlowJSON, fbSlow)
	c := fbBackend(fbSlowJSON, fbSlow)
	defer closeBackends(a, b, c)
	h, _ := tfGateway(t, a, b, c, nil)

	start := time.Now()
	rec := routerChat(t, h, routerName, routerKeyword, nil)
	elapsed := time.Since(start)

	require.Equal(t, http.StatusGatewayTimeout, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "did not start responding in time")
	assert.Equal(t, int64(1), c.count())
	assert.Equal(t, int64(1), b.count(), "one extra attempt, never a second")
	assert.Equal(t, int64(0), a.count())
	assert.GreaterOrEqual(t, elapsed, 2*fbTimeout)
	assert.Less(t, elapsed, 3*fbTimeout+fbTimeout/2, "the extra attempt keeps the first-byte deadline")
}

func TestTimeoutFallback_ExceedsMaxAttemptsByOne(t *testing.T) {
	a := newRouterBackend(200, successRespBody)
	b := newRouterBackend(200, successRespBody)
	c := fbBackend(fbSlowJSON, fbSlow)
	defer closeBackends(a, b, c)
	h, gw := tfGateway(t, a, b, c, func(cfg *Config) { cfg.SmartRouters[routerName].MaxAttempts = 1 })

	rec := routerChat(t, h, routerName, routerKeyword, nil)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "beta/b1", rec.Header().Get(headerRoutedModel))
	assert.Equal(t, int64(1), c.count())
	assert.Equal(t, int64(1), b.count())
	assert.Equal(t, int64(1), fallbackOutcomes(gw))
}

func TestTimeoutFallback_StartsBelowFirstAttemptedTier(t *testing.T) {
	a := newRouterBackend(200, successRespBody)
	b := fbBackend(fbSlowJSON, fbSlow)
	c := fbBackend(fbSlowJSON, fbSlow)
	defer closeBackends(a, b, c)
	h, _ := tfGateway(t, a, b, c, func(cfg *Config) {
		cfg.SmartRouters[routerName].KeywordRules = []SmartRouterKeywordRule{{Tier: "t1", Keywords: []string{tfMidKeyword}}}
	})

	rec := routerChat(t, h, routerName, tfMidKeyword, nil)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "alpha/a1", rec.Header().Get(headerRoutedModel), "t1 and t2 were slow, so the fallback is t0")
	assert.Equal(t, "t1", rec.Header().Get(headerRouterDowngraded), "the first attempted tier, not the last one tried")
	assert.Equal(t, int64(1), b.count())
	assert.Equal(t, int64(1), c.count())
}

func TestTimeoutFallback_NoTierBelowStartTier(t *testing.T) {
	a := fbBackend(fbSlowJSON, fbSlow)
	b := fbBackend(fbSlowJSON, fbSlow)
	c := fbBackend(fbSlowJSON, fbSlow)
	defer closeBackends(a, b, c)
	h, gw := tfGateway(t, a, b, c, nil)

	rec := routerChat(t, h, routerName, "hi", nil)

	require.Equal(t, http.StatusGatewayTimeout, rec.Code, rec.Body.String())
	assert.Equal(t, int64(3), a.count()+b.count()+c.count(), "the plan went upward and nothing is lower than t0")
	assert.Zero(t, fallbackOutcomes(gw))
}

func TestTimeoutFallback_SkipsTierWithoutUsableCandidate(t *testing.T) {
	no := false
	tests := []struct {
		name    string
		mut     func(*Config)
		content any
		want    string
	}{
		{
			name:    "access denied on the tier below",
			mut:     func(cfg *Config) { cfg.Groups["default"].Models = []string{routerName, "a1", "c1"} },
			content: routerKeyword,
			want:    "alpha/a1",
		},
		{
			name: "context window too small on the tier below",
			mut: func(cfg *Config) {
				cfg.ModelMeta = map[string]*ModelMetaConfig{"b1": {ContextTokens: 50}}
			},
			content: routerKeyword + " " + strings.Repeat("word ", 400),
			want:    "alpha/a1",
		},
		{
			name: "no vision on the tier below",
			mut: func(cfg *Config) {
				cfg.ModelMeta = map[string]*ModelMetaConfig{"b1": {Vision: &no}}
			},
			content: []any{
				map[string]any{"type": "text", "text": routerKeyword},
				map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,AAAA"}},
			},
			want: "alpha/a1",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := newRouterBackend(200, successRespBody)
			b := newRouterBackend(200, successRespBody)
			c := fbBackend(fbSlowJSON, fbSlow)
			defer closeBackends(a, b, c)
			h, _ := tfGateway(t, a, b, c, tt.mut)

			rec := routerChat(t, h, routerName, tt.content, nil)

			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			assert.Equal(t, tt.want, rec.Header().Get(headerRoutedModel))
			assert.Equal(t, int64(0), b.count(), "the unusable model is never called")
			assert.Equal(t, "t2", rec.Header().Get(headerRouterDowngraded))
		})
	}
}

func TestTimeoutFallback_NeverUsesTooSmallModel(t *testing.T) {
	a := newRouterBackend(200, successRespBody)
	b := newRouterBackend(200, successRespBody)
	c := fbBackend(fbSlowJSON, fbSlow)
	defer closeBackends(a, b, c)
	h, _ := tfGateway(t, a, b, c, func(cfg *Config) {
		cfg.ModelMeta = map[string]*ModelMetaConfig{"a1": {ContextTokens: 50}, "b1": {ContextTokens: 50}}
	})

	rec := routerChat(t, h, routerName, routerKeyword+" "+strings.Repeat("word ", 400), nil)

	require.Equal(t, http.StatusGatewayTimeout, rec.Code, rec.Body.String())
	assert.Equal(t, int64(0), a.count()+b.count(), "the 504 stands when every lower tier is too small")
}

func TestTimeoutFallback_NotAfterBytesWritten(t *testing.T) {
	a := newRouterBackend(200, successRespBody)
	b := newRouterBackend(200, successRespBody)
	c := fbBackend(fbEventThenStall, 4*fbTimeout)
	defer closeBackends(a, b, c)
	h, gw := tfGateway(t, a, b, c, nil)

	rec := routerChat(t, h, routerName, routerKeyword, map[string]any{"stream": true})

	assert.True(t, strings.HasPrefix(rec.Body.String(), fbChunk), rec.Body.String())
	assert.Equal(t, int64(0), a.count()+b.count())
	assert.Empty(t, rec.Header().Get(headerRouterDowngraded))
	assert.Zero(t, fallbackOutcomes(gw))
}

func TestTimeoutFallback_NotOnNonTimeoutFailure(t *testing.T) {
	a := newRouterBackend(200, successRespBody)
	b := newRouterBackend(200, successRespBody)
	c := newRouterBackend(503, routerFail)
	defer closeBackends(a, b, c)
	h, gw := tfGateway(t, a, b, c, nil)

	rec := routerChat(t, h, routerName, routerKeyword, nil)

	assert.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	assert.Equal(t, int64(0), a.count()+b.count())
	assert.Zero(t, fallbackOutcomes(gw))
	assert.Empty(t, fallbackEvents(gw))
}

func TestTimeoutFallback_NotWhenLastErrorIsClientError(t *testing.T) {
	a := newRouterBackend(200, successRespBody)
	b := fbBackend(fbSlowJSON, fbSlow)
	c := newRouterBackend(400, routerFail)
	defer closeBackends(a, b, c)
	h, gw := tfGateway(t, a, b, c, func(cfg *Config) {
		cfg.SmartRouters[routerName].KeywordRules = []SmartRouterKeywordRule{{Tier: "t1", Keywords: []string{tfMidKeyword}}}
	})

	rec := routerChat(t, h, routerName, tfMidKeyword, nil)

	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Equal(t, int64(0), a.count(), "a client error after a slow attempt is not a timeout failure")
	assert.Zero(t, fallbackOutcomes(gw))
}

func TestTimeoutFallback_AnthropicMessagesShape(t *testing.T) {
	a := newRouterBackend(200, successRespBody)
	b := newRouterBackend(200, successRespBody)
	c := fbBackend(fbSlowJSON, fbSlow)
	defer closeBackends(a, b, c)
	h, _ := tfGateway(t, a, b, c, nil)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, newUnifiedRequest(t, http.MethodPost, "/v1/messages", "sk-alice", map[string]any{
		"model": routerName, "max_tokens": 16,
		"messages": []any{map[string]any{"role": "user", "content": routerKeyword}},
	}))

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "beta/b1", rec.Header().Get(headerRoutedModel))
	assert.Equal(t, "t2", rec.Header().Get(headerRouterDowngraded))
	var env struct {
		Type string `json:"type"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
	assert.Equal(t, "message", env.Type, "the Anthropic envelope survives the extra attempt")
}

func TestTimeoutFallback_AnthropicMessagesStillTimesOut(t *testing.T) {
	a := newRouterBackend(200, successRespBody)
	b := fbBackend(fbSlowJSON, fbSlow)
	c := fbBackend(fbSlowJSON, fbSlow)
	defer closeBackends(a, b, c)
	h, _ := tfGateway(t, a, b, c, nil)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, newUnifiedRequest(t, http.MethodPost, "/v1/messages", "sk-alice", map[string]any{
		"model": routerName, "max_tokens": 16,
		"messages": []any{map[string]any{"role": "user", "content": routerKeyword}},
	}))

	require.Equal(t, http.StatusGatewayTimeout, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"type":"error"`)
}

func TestTimeoutFallback_StreamingPath(t *testing.T) {
	a := newRouterBackend(200, successRespBody)
	b := fbBackend(fbHeadersThenPingThenStall, 0)
	c := fbBackend(fbHeadersThenPingThenStall, fbSlow)
	defer closeBackends(a, b, c)
	h, gw := tfGateway(t, a, b, c, nil)

	start := time.Now()
	rec := routerChat(t, h, routerName, routerKeyword, map[string]any{"stream": true})
	elapsed := time.Since(start)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "beta/b1", rec.Header().Get(headerRoutedModel))
	assert.Equal(t, "t2", rec.Header().Get(headerRouterDowngraded))
	assert.Contains(t, rec.Body.String(), "[DONE]")
	assert.Less(t, elapsed, fbSlow/2)
	assert.Equal(t, int64(1), fallbackOutcomes(gw))
}

func TestTimeoutFallback_ClientGoneNoFallback(t *testing.T) {
	a := newRouterBackend(200, successRespBody)
	b := newRouterBackend(200, successRespBody)
	c := fbBackend(fbSlowJSON, fbSlow)
	defer closeBackends(a, b, c)
	h, _ := tfGateway(t, a, b, c, nil)

	ctx, cancel := context.WithTimeout(context.Background(), fbTimeout/2)
	defer cancel()
	req := newUnifiedRequest(t, http.MethodPost, "/v1/chat/completions", "sk-alice", map[string]any{
		"model": routerName, "messages": []any{map[string]any{"role": "user", "content": routerKeyword}},
	}).WithContext(ctx)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	assert.Equal(t, int64(0), b.count()+a.count(), "a client that left gets no extra attempt")
}

func TestTimeoutFallback_SessionPinNotRaised(t *testing.T) {
	empty := `{"choices":[{"message":{"role":"assistant","content":""},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":0}}`
	a := newRouterBackend(200, empty)
	b := fbBackend(fbSlowJSON, fbSlow)
	c := fbBackend(fbSlowJSON, fbSlow)
	defer closeBackends(a, b, c)
	h, gw := tfGateway(t, a, b, c, func(cfg *Config) {
		rc := cfg.SmartRouters[routerName]
		rc.Classifier = smartClassifierV2
		rc.Session = &SmartRouterSessionConfig{Enabled: true}
		rc.KeywordRules = []SmartRouterKeywordRule{{Tier: "t1", Keywords: []string{tfMidKeyword}}}
	})
	gw.routerSessions = newRouterSessions(nil, syncSpawn, time.Now, nil)
	meta := map[string]any{"metadata": map[string]any{"user_id": "u1"}}

	rec := routerChat(t, h, routerName, tfMidKeyword, meta)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "t0", rec.Header().Get(headerRouterTier))
	assert.Equal(t, routerReasonFallback, rec.Header().Get(headerRouterReason))
	assert.Equal(t, 1, onlySession(t, gw).pin, "a bad answer from the fallback tier must not pin the session upward")
}

func TestTimeoutFallback_NextTurnReplansNormally(t *testing.T) {
	a := newRouterBackend(200, successRespBody)
	b := newRouterBackend(200, successRespBody)
	c := fbBackend(fbSlowJSON, fbSlow)
	defer closeBackends(a, b, c)
	h, _ := tfGateway(t, a, b, c, nil)

	first := routerChat(t, h, routerName, routerKeyword, nil)
	require.Equal(t, "t1", first.Header().Get(headerRouterTier))
	second := routerChat(t, h, routerName, "hi", nil)

	require.Equal(t, http.StatusOK, second.Code)
	assert.Equal(t, "t0", second.Header().Get(headerRouterTier))
	assert.Empty(t, second.Header().Get(headerRouterDowngraded), "the fallback does not outlive its request")
}

func TestTimeoutFallback_CalibrationNotCounted(t *testing.T) {
	gw, _ := calibGateway(t, &SmartRouterCalibrationConfig{Mode: smartCalibShadow})
	read := func(tier string) int64 {
		bucket := bucketFor(gw.limiter.now(), windowHour)
		v, ok := gw.limiter.storeGetMulti([]string{routerCalibKeyFor(routerName, tier, "n", bucket)})
		require.True(t, ok)
		return v[0]
	}
	p := &routerPlan{router: routerName, reason: smartReasonScore, startTier: "t1", calibrate: true}
	for _, tier := range []string{"t1", "t2", "t0"} {
		p.entries = append(p.entries, routerPlanEntry{tier: tier})
	}
	p.fallbackAt = 2
	p.fallbackFrom = "t1"
	gw.countCalibration(p, 2, true, true)
	gw.countCalibration(p, 2, true, false)
	gw.countCalibration(p, 0, false, false)
	for _, tier := range []string{"t0", "t1", "t2"} {
		assert.Zero(t, read(tier), tier)
	}
}

func TestTimeoutFallback_OutcomeReasonAndRequestReason(t *testing.T) {
	p := &routerPlan{router: routerName, reason: smartReasonScore, startTier: "t1"}
	p.entries = []routerPlanEntry{{tier: "t1"}, {tier: "t0"}}
	assert.Equal(t, smartReasonScore, routerRequestReason(p))
	p.fallbackAt = 1
	assert.Equal(t, routerReasonFallback, routerRequestReason(p))
	assert.Equal(t, routerReasonFallback, routerReasonNames[routerReasonsMax-1])
}

func TestTimeoutFallbackRank(t *testing.T) {
	t.Parallel()
	usable := func(set ...int) func(int) bool {
		return func(r int) bool {
			for _, s := range set {
				if s == r {
					return true
				}
			}
			return false
		}
	}
	tests := []struct {
		ok    func(int) bool
		name  string
		first int
		want  int
	}{
		{name: "directly below", first: 2, ok: usable(0, 1), want: 1},
		{name: "skips an empty tier", first: 2, ok: usable(0), want: 0},
		{name: "nothing below", first: 2, ok: usable(2, 3), want: -1},
		{name: "first tier has no lower tier", first: 0, ok: usable(0, 1, 2), want: -1},
		{name: "highest usable below wins", first: 3, ok: usable(0, 1, 2), want: 2},
		{name: "never at or above the first tier", first: 1, ok: usable(1, 2), want: -1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, routerFallbackRank(tt.first, tt.ok))
		})
	}
}

func TestTimeoutFallbackConfig(t *testing.T) {
	two := []SmartRouterTier{{Name: "t0", Models: []string{"a"}}, {Name: "t1", MinScore: 300, Models: []string{"b"}}}
	one := two[:1]
	tests := []struct {
		name    string
		wantErr string
		cfg     SmartRouterConfig
	}{
		{name: "valid", cfg: SmartRouterConfig{TimeoutFallback: true, FirstByteTimeout: "5s", Tiers: two}, wantErr: ""},
		{name: "off needs nothing", cfg: SmartRouterConfig{Tiers: one}, wantErr: ""},
		{name: "needs firstByteTimeout", cfg: SmartRouterConfig{TimeoutFallback: true, Tiers: two}, wantErr: "firstByteTimeout"},
		{name: "needs two tiers", cfg: SmartRouterConfig{TimeoutFallback: true, FirstByteTimeout: "5s", Tiers: one}, wantErr: "two tiers"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rt, err := compileSmartRouter("r", &tt.cfg, nil)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "timeoutFallback")
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.cfg.TimeoutFallback, rt.timeoutFallback)
		})
	}
}

func TestTimeoutFallbackShownInAdminRouterView(t *testing.T) {
	a := newRouterBackend(200, successRespBody)
	b := newRouterBackend(200, successRespBody)
	c := fbBackend(fbSlowJSON, fbSlow)
	defer closeBackends(a, b, c)
	h, gw := tfGateway(t, a, b, c, nil)

	views := gw.buildAdminRouterViews()
	require.Len(t, views, 1)
	assert.True(t, views[0].TimeoutFallback)
	assert.Zero(t, views[0].FellBack)

	require.Equal(t, http.StatusOK, routerChat(t, h, routerName, routerKeyword, nil).Code)

	views = gw.buildAdminRouterViews()
	assert.Equal(t, int64(1), views[0].FellBack)
	raw, err := json.Marshal(views[0])
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"timeoutFallback":true`)
	assert.Contains(t, string(raw), `"fellBack":1`)
}
