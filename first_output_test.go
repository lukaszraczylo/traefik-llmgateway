package traefikllmgateway

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	roleEvent   = `data: {"choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}` + "\n\n"
	textEvent   = `data: {"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":null}]}` + "\n\n"
	finishEvent = `data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n" + "data: [DONE]\n\n"
)

func TestEventHasOutput(t *testing.T) {
	t.Parallel()
	for name, data := range map[string]string{
		"openai text":          `{"choices":[{"delta":{"content":"a"}}]}`,
		"openai array content": `{"choices":[{"delta":{"content":[{"type":"text","text":"a"}]}}]}`,
		"reasoning_content":    `{"choices":[{"delta":{"reasoning_content":"a"}}]}`,
		"reasoning":            `{"choices":[{"delta":{"reasoning":"a"}}]}`,
		"refusal":              `{"choices":[{"delta":{"refusal":"no"}}]}`,
		"tool call only":       `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"f","arguments":""}}]}}]}`,
		"function call":        `{"choices":[{"delta":{"function_call":{"name":"f"}}}]}`,
		"anthropic text":       `{"type":"content_block_delta","delta":{"type":"text_delta","text":"a"}}`,
		"anthropic thinking":   `{"type":"content_block_delta","delta":{"type":"thinking_delta","thinking":"a"}}`,
		"anthropic tool start": `{"type":"content_block_start","content_block":{"type":"tool_use","id":"t","name":"f","input":{}}}`,
		"anthropic tool args":  `{"type":"content_block_delta","delta":{"type":"input_json_delta","partial_json":"{"}}`,
		"gemini text":          `{"candidates":[{"content":{"parts":[{"text":"a"}],"role":"model"}}]}`,
		"gemini call":          `{"candidates":[{"content":{"parts":[{"functionCall":{"name":"f","args":{}}}]}}]}`,
		// The model has read the prompt, and may now think without a byte until the text.
		"empty thinking block": `{"type":"content_block_start","content_block":{"type":"thinking","thinking":""}}`,
		"images":               `{"choices":[{"delta":{"content":null,"images":[{"type":"image_url"}]}}]}`,
		"audio":                `{"choices":[{"delta":{"audio":{"data":"AA=="}}}]}`,
		"gemini code":          `{"candidates":[{"content":{"parts":[{"executableCode":{"code":"1"}}]}}]}`,
		"mcp tool use":         `{"type":"content_block_start","content_block":{"type":"mcp_tool_use","id":"t","input":{}}}`,
		"spaced colon":         `{"choices":[{"delta":{"content" : "a"}}]}`,
		"spaced type":          `{"type" : "content_block_start","content_block":{"type" : "tool_use"}}`,
	} {
		assert.True(t, smartEventHasOutput([]byte(data)), name)
	}
	for name, data := range map[string]string{
		"role only":               `{"choices":[{"delta":{"role":"assistant"}}]}`,
		"empty content":           `{"choices":[{"delta":{"role":"assistant","content":"","reasoning_content":null,"tool_calls":[]}}]}`,
		"usage":                   `{"choices":[],"usage":{"completion_tokens_details":{"reasoning_tokens":3}}}`,
		"ping":                    `{"type":"ping"}`,
		"message_start":           `{"type":"message_start","message":{"role":"assistant","content":[]}}`,
		"empty text block":        `{"type":"content_block_start","content_block":{"type":"text","text":""}}`,
		"spaced empty content":    `{"choices":[{"delta":{"content" : ""}}]}`,
		"gemini role only":        `{"candidates":[{"content":{"role":"model"}}]}`,
		"error":                   `{"error":{"message":"boom"}}`,
		"word inside a tool name": `{"choices":[{"delta":{"role":"assistant","name":"\"content\":\"x"}}]}`,
	} {
		assert.False(t, smartEventHasOutput([]byte(data)), name)
	}
}

func TestOutputDetectorAcrossReads(t *testing.T) {
	t.Parallel()
	stream := ": keep-alive\n\nevent: ping\ndata: {\"type\":\"ping\"}\n\n" + roleEvent + textEvent
	want := strings.Index(stream, `"hi"`)
	d := outputDetector{}
	for i := 0; i < len(stream); i++ {
		if d.feed([]byte(stream[i : i+1])) {
			assert.Greater(t, i, want)
			return
		}
	}
	t.Fatal("no output found")
}

// timedUpstream sends headers after headerWait, lead at once, then the rest after tokenWait.
type timedUpstream struct {
	srv                   *httptest.Server
	lead, rest            string
	calls                 int64
	headerWait, tokenWait time.Duration
}

func newTimedUpstream(t *testing.T, headerWait, tokenWait time.Duration, lead, rest string) *timedUpstream {
	t.Helper()
	u := &timedUpstream{headerWait: headerWait, tokenWait: tokenWait, lead: lead, rest: rest}
	u.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&u.calls, 1)
		_, _ = io.Copy(io.Discard, r.Body)
		wait := func(d time.Duration) bool {
			select {
			case <-time.After(d):
				return true
			case <-r.Context().Done():
				return false
			}
		}
		if !wait(u.headerWait) {
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, u.lead)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		if !wait(u.tokenWait) {
			return
		}
		_, _ = io.WriteString(w, u.rest)
	}))
	t.Cleanup(u.srv.Close)
	return u
}

func firstOutputGateway(t *testing.T, a, b *timedUpstream, mut func(*SmartRouterConfig)) (http.Handler, *Gateway) {
	t.Helper()
	c := newRouterBackend(200, successRespBody)
	t.Cleanup(c.srv.Close)
	cfg := routerTestConfig(&routerBackend{srv: a.srv}, &routerBackend{srv: b.srv}, c, twoCandidateTiers())
	cfg.Metrics = &MetricsConfig{Enabled: true}
	cfg.SmartRouters[routerName].FirstOutputDeadline = true
	cfg.SmartRouters[routerName].FirstByteTimeout = "5s"
	if mut != nil {
		mut(cfg.SmartRouters[routerName])
	}
	return buildRouterGateway(t, cfg)
}

func twoCandidateTiers() []SmartRouterTier {
	return []SmartRouterTier{{Name: "t0", MinScore: 0, Models: []string{"a1", "b1"}}}
}

func streamChat(t *testing.T, h http.Handler, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, newUnifiedRequest(t, http.MethodPost, path, "sk-alice", map[string]any{
		"model": routerName, "stream": true, "max_tokens": 100,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}))
	return rec
}

// shortDeadline is under the config minimum, so tests set it on the built router.
func shortDeadline(gw *Gateway, d time.Duration) { gw.registry.routers[routerName].firstByte = d }

func TestFirstOutputDeadlineFailsOverWithNothingSent(t *testing.T) {
	for _, path := range []string{"/v1/chat/completions", "/v1/messages"} {
		stuck := newTimedUpstream(t, 0, 10*time.Second, roleEvent, textEvent+finishEvent)
		good := newTimedUpstream(t, 0, 0, roleEvent, textEvent+finishEvent)
		h, gw := firstOutputGateway(t, stuck, good, nil)
		shortDeadline(gw, 200*time.Millisecond)
		rec := streamChat(t, h, path)
		require.Equal(t, 200, rec.Code, "%s: %s", path, rec.Body.String())
		assert.Equal(t, "beta/b1", rec.Header().Get(headerRoutedModel), path)
		assert.Equal(t, int64(1), atomic.LoadInt64(&stuck.calls))
		assert.NotContains(t, rec.Body.String(), "error", path)
		assert.Equal(t, 1, strings.Count(rec.Body.String(), `"role":"assistant"`), "%s: nothing of the first attempt went out", path)
	}
}

func TestFirstOutputOffKeepsTheFirstEventDeadline(t *testing.T) {
	slow := newTimedUpstream(t, 0, 500*time.Millisecond, roleEvent, textEvent+finishEvent)
	good := newTimedUpstream(t, 0, 0, roleEvent, textEvent+finishEvent)
	h, gw := firstOutputGateway(t, slow, good, func(rc *SmartRouterConfig) { rc.FirstOutputDeadline = false })
	shortDeadline(gw, 200*time.Millisecond)
	rec := streamChat(t, h, "/v1/chat/completions")
	assert.Equal(t, "alpha/a1", rec.Header().Get(headerRoutedModel), "the role event satisfies the old deadline")
	assert.Equal(t, roleEvent+textEvent+finishEvent, rec.Body.String())
}

func TestFirstOutputKeepsBytesAndOrder(t *testing.T) {
	lead := ": hello\n\n" + roleEvent + roleEvent
	rest := textEvent + finishEvent
	bodies := map[bool]string{}
	for _, on := range []bool{true, false} {
		up := newTimedUpstream(t, 0, 50*time.Millisecond, lead, rest)
		h, gw := firstOutputGateway(t, up, up, func(rc *SmartRouterConfig) { v := on; rc.FirstOutputSignal = &v })
		shortDeadline(gw, 2*time.Second)
		rec := streamChat(t, h, "/v1/chat/completions")
		require.Equal(t, 200, rec.Code)
		assert.Equal(t, "text/event-stream", rec.Header().Get("Content-Type"))
		bodies[on] = rec.Body.String()
	}
	assert.Equal(t, bodies[false], bodies[true])
}

func TestFirstOutputStreamWithoutOutputArrives(t *testing.T) {
	up := newTimedUpstream(t, 0, 0, roleEvent, finishEvent)
	h, gw := firstOutputGateway(t, up, up, nil)
	shortDeadline(gw, 2*time.Second)
	rec := streamChat(t, h, "/v1/chat/completions")
	assert.Equal(t, roleEvent+finishEvent, rec.Body.String())
	assert.NotContains(t, scrape(gw), "llmgateway_upstream_first_output_seconds_count")
}

// After the hold budget the client has bytes, so the deadline can only end the stream.
func TestFirstOutputDeadlineAfterTheHoldBudget(t *testing.T) {
	stuck := newTimedUpstream(t, 0, 10*time.Second, roleEvent, textEvent)
	good := newTimedUpstream(t, 0, 0, roleEvent, textEvent+finishEvent)
	h, gw := firstOutputGateway(t, stuck, good, nil)
	shortDeadline(gw, 300*time.Millisecond)
	gw.holdMax = 50 * time.Millisecond
	rec := streamChat(t, h, "/v1/chat/completions")
	assert.Contains(t, rec.Body.String(), roleEvent)
	assert.Contains(t, rec.Body.String(), routerSlowMessage)
	assert.Zero(t, atomic.LoadInt64(&good.calls))
}

func TestFirstOutputSizeCapReleases(t *testing.T) {
	big := strings.Repeat(roleEvent, holdMaxBytes/len(roleEvent)+10)
	stuck := newTimedUpstream(t, 0, 10*time.Second, big, textEvent)
	h, gw := firstOutputGateway(t, stuck, stuck, nil)
	shortDeadline(gw, 300*time.Millisecond)
	rec := streamChat(t, h, "/v1/chat/completions")
	assert.Greater(t, rec.Body.Len(), holdMaxBytes)
	assert.Equal(t, int64(1), atomic.LoadInt64(&stuck.calls))
}

// A server with an instant role event and slow tokens loses to one with slow headers and fast tokens.
func TestFirstOutputBanditPrefersTheFastSite(t *testing.T) {
	for _, on := range []bool{true, false} {
		instantRole := newTimedUpstream(t, 0, 120*time.Millisecond, roleEvent, textEvent+finishEvent)
		slowHeaders := newTimedUpstream(t, 30*time.Millisecond, 0, roleEvent, textEvent+finishEvent)
		h, gw := firstOutputGateway(t, instantRole, slowHeaders, func(rc *SmartRouterConfig) {
			v := on
			rc.FirstOutputSignal = &v
			rc.Selection = smartSelectionAdaptive
			rc.Adaptive = &SmartRouterAdaptiveConfig{ExplorePct: zeroPct()}
		})
		for i := 0; i < 16; i++ {
			streamChat(t, h, "/v1/chat/completions")
		}
		rt := gw.registry.routers[routerName]
		fast, _ := rt.bandit.averages("t0", resolveCandidate{providerName: "beta", upstreamModel: "b1"})
		slow, _ := rt.bandit.averages("t0", resolveCandidate{providerName: "alpha", upstreamModel: "a1"})
		require.Positive(t, fast)
		require.Positive(t, slow)
		if on {
			assert.Greater(t, slow, 2*fast, "first output shows the wait")
		} else {
			assert.Less(t, slow, fast, "the first byte hides the wait")
		}
	}
}

func TestFirstOutputLogAndMetric(t *testing.T) {
	up := newTimedUpstream(t, 0, 30*time.Millisecond, roleEvent, textEvent+finishEvent)
	h, gw := firstOutputGateway(t, up, up, nil)
	sink := &logSink{}
	gw.requestOut = sink
	streamChat(t, h, "/v1/chat/completions")
	assert.Regexp(t, `"firstOutputMs":[1-9]`, sink.String())
	assert.Contains(t, scrape(gw), `llmgateway_upstream_first_output_seconds_count{provider=`)
}
