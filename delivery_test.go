package traefikllmgateway

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The signal alone only measures: bytes, flush points and header time stay as without it.
func TestFirstOutputSignalDoesNotChangeDelivery(t *testing.T) {
	before := recordDelivery(t, func(rc *SmartRouterConfig) { rc.FirstOutputSignal = new(bool) })
	now := recordDelivery(t, nil)
	assert.Equal(t, before, now)
	require.NotEmpty(t, now)
	assert.True(t, strings.HasPrefix(now[0], "header 200"), "%v", now)
}

func TestFirstOutputDeadlineNeedsFirstByteTimeout(t *testing.T) {
	b := newRouterBackend(200, successRespBody)
	t.Cleanup(b.srv.Close)
	cfg := routerTestConfig(b, b, b, twoCandidateTiers())
	cfg.SmartRouters[routerName].FirstOutputDeadline = true
	_, err := New(context.Background(), http.NotFoundHandler(), cfg, "test")
	require.ErrorContains(t, err, "firstOutputDeadline needs firstByteTimeout")
}

const (
	antStart    = "event: message_start\n" + `data: {"type":"message_start","message":{"id":"m","role":"assistant","content":[],"usage":{"input_tokens":7000,"output_tokens":1}}}` + "\n\n"
	antThinking = "event: content_block_start\n" + `data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}` + "\n\n"
	antRest     = "event: content_block_delta\n" + `data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"a"}}` + "\n\n" +
		"event: message_delta\n" + `data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}` + "\n\n" +
		"event: message_stop\n" + `data: {"type":"message_stop"}` + "\n\n"
	emptyRole = `data: {"choices":[{"delta":{"role":"assistant","content":""}}]}` + "\n\n"
)

func anthropicGateway(t *testing.T, a, b *timedUpstream, mut func(*Config)) (http.Handler, *Gateway) {
	t.Helper()
	spare := newRouterBackend(200, successRespBody)
	t.Cleanup(spare.srv.Close)
	cfg := routerTestConfig(&routerBackend{srv: a.srv}, &routerBackend{srv: b.srv}, spare, twoCandidateTiers())
	cfg.Providers["alpha"].Type, cfg.Providers["beta"].Type = "anthropic", "anthropic"
	rc := cfg.SmartRouters[routerName]
	rc.FirstOutputDeadline, rc.FirstByteTimeout = true, "5s"
	if mut != nil {
		mut(cfg)
	}
	return buildRouterGateway(t, cfg)
}

func TestSilentThinkingMeetsTheDeadline(t *testing.T) {
	up := newTimedUpstream(t, 0, 500*time.Millisecond, antStart+antThinking, antRest)
	h, gw := anthropicGateway(t, up, up, nil)
	shortDeadline(gw, 200*time.Millisecond)
	rec := streamChat(t, h, "/v1/messages")
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, int64(1), up.calls)
}

func TestDroppedAttemptChargesNothing(t *testing.T) {
	good := newTimedUpstream(t, 0, 0, antStart, antRest)
	h, gw := anthropicGateway(t, newDroppingUpstream(t, antStart), good, func(c *Config) {
		c.Users.Inline[0].Limits = &LimitsConfig{TokensPerDay: 10000}
	})
	sink := &logSink{}
	gw.requestOut = sink
	rec := streamChat(t, h, "/v1/messages")
	require.Equal(t, 200, rec.Code, rec.Body.String())
	line := sink.one(t)
	assert.Equal(t, float64(2), line["attempts"])
	assert.Equal(t, float64(7000), line["promptTokens"])
	assert.Equal(t, 200, streamChat(t, h, "/v1/messages").Code, "7000 of 10000 tokens are used")
}

func TestDroppedRoleEventIsNotEstimated(t *testing.T) {
	h, gw := firstOutputGateway(t, newDroppingUpstream(t, emptyRole), newDroppingUpstream(t, emptyRole), func(rc *SmartRouterConfig) {
		rc.Tiers[0].Models = []string{"a1"}
	})
	sink := &logSink{}
	gw.requestOut = sink
	assert.Equal(t, http.StatusBadGateway, streamChat(t, h, "/v1/chat/completions").Code)
	line := sink.one(t)
	assert.Equal(t, float64(0), line["promptTokens"])
	assert.Equal(t, float64(0), line["completionTokens"])
}

// panicAfterWrite writes to the held response and then fails as a broken adapter would.
type panicAfterWrite struct{ providerAdapter }

func (p panicAfterWrite) chatCompletion(_ context.Context, w http.ResponseWriter, _ map[string]any) (usage, error) {
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = io.WriteString(w, roleEvent)
	panic("adapter failed")
}

// Run under -race: a timer that outlives the panic writes to a response net/http has finished.
func TestAdapterPanicEndsTheHoldTimer(t *testing.T) {
	up := newTimedUpstream(t, 0, 0, roleEvent, finishEvent)
	h, gw := firstOutputGateway(t, up, up, nil)
	gw.holdMax = 30 * time.Millisecond
	gw.registry.adapters["alpha"] = panicAfterWrite{gw.registry.adapters["alpha"]}
	srv := httptest.NewServer(h)
	defer srv.Close()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"`+routerName+`","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer sk-alice")
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	require.NoError(t, res.Body.Close())
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, http.StatusInternalServerError, res.StatusCode)
	assert.NotContains(t, string(body), "data:")
}

func TestHeldStreamOutlivesMaxTotalDuration(t *testing.T) {
	up := newTimedUpstream(t, 0, 500*time.Millisecond, roleEvent, textEvent+finishEvent)
	h, gw := firstOutputGateway(t, up, up, nil)
	gw.maxTotalDuration = 200 * time.Millisecond
	rec := streamChat(t, h, "/v1/chat/completions")
	assert.Equal(t, roleEvent+textEvent+finishEvent, rec.Body.String())
}

func TestDroppedAttemptKeepsMaxTotalDuration(t *testing.T) {
	stuck := newTimedUpstream(t, 10*time.Second, 0, roleEvent, textEvent)
	h, gw := firstOutputGateway(t, newDroppingUpstream(t, roleEvent), stuck, nil)
	gw.maxTotalDuration = 300 * time.Millisecond
	rec := streamChat(t, h, "/v1/chat/completions")
	assert.Equal(t, http.StatusGatewayTimeout, rec.Code, rec.Body.String())
}

func TestReleaseKeepsANewerLiveHeader(t *testing.T) {
	dst := httptest.NewRecorder()
	dst.Header().Set(rateLimitPolicyHeader, "old")
	dst.Header().Set("Retry-After", "1")
	h := newHoldWriter(dst, time.Minute, func(any) {}, nil)
	dst.Header().Set(rateLimitPolicyHeader, "new")
	h.Header().Del("Retry-After")
	h.Header().Set("Content-Type", "text/event-stream")
	h.WriteHeader(http.StatusOK)
	h.release()
	assert.Equal(t, "new", dst.Header().Get(rateLimitPolicyHeader))
	assert.Empty(t, dst.Header().Get("Retry-After"))
	assert.Equal(t, "text/event-stream", dst.Header().Get("Content-Type"))
}
