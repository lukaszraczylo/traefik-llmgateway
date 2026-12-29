package traefikllmgateway

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strings"
	"sync"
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

// The budget can end while the adapter still sets headers; the timer must not read them.
func TestHoldTimerNeverRacesTheAdapterHeaders(t *testing.T) {
	for i := 0; i < 300; i++ {
		dst := httptest.NewRecorder()
		h := newHoldWriter(dst, time.Duration(i%20)*time.Microsecond, func(any) {}, nil)
		header := h.Header()
		for j := 0; j < 50; j++ {
			header.Set("X-Attempt", "a")
			header.Del("X-Attempt")
		}
		header.Set("Content-Type", "text/event-stream")
		_, err := h.Write([]byte("data: a\n\n"))
		require.NoError(t, err)
		h.stopTimer()
		h.finish(false)
		require.Equal(t, "text/event-stream", dst.Header().Get("Content-Type"), "iteration %d", i)
		require.Equal(t, "data: a\n\n", dst.Body.String())
	}
}

func TestHoldBudgetBeforeWriteHeaderLosesNoHeader(t *testing.T) {
	t.Parallel()
	dst := httptest.NewRecorder()
	h := newHoldWriter(dst, time.Hour, func(any) {}, nil)
	header := h.Header()
	h.expire()
	assert.Empty(t, dst.Header(), "the timer touches no header map before the adapter committed")
	header.Set("Content-Type", "text/event-stream")
	h.WriteHeader(http.StatusOK)
	assert.Equal(t, "text/event-stream", dst.Header().Get("Content-Type"))
	assert.False(t, h.holding(), "the due release happens on the adapter's goroutine")
}

func TestHoldStopTimerBeatsAParkedCallback(t *testing.T) {
	dst := httptest.NewRecorder()
	h := newHoldWriter(dst, time.Hour, func(any) {}, nil)
	_, err := h.Write([]byte("data: a\n\n"))
	require.NoError(t, err)

	h.mu.Lock()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); h.expire() }()
	time.Sleep(20 * time.Millisecond)
	go func() { defer wg.Done(); h.stopTimer() }()
	time.Sleep(20 * time.Millisecond)
	h.mu.Unlock()
	wg.Wait()

	assert.True(t, h.holding(), "a callback that began before stopTimer releases nothing")
	assert.Zero(t, dst.Body.Len())
}

type panicResponse struct{ *httptest.ResponseRecorder }

func (panicResponse) Write([]byte) (int, error) { panic("client writer") }

func TestHoldTimerPanicLeavesTheWriterUsable(t *testing.T) {
	t.Parallel()
	var got any
	h := newHoldWriter(panicResponse{httptest.NewRecorder()}, time.Hour, func(rec any) { got = rec }, nil)
	_, err := h.Write([]byte("data: a\n\n"))
	require.NoError(t, err)
	h.expire()
	assert.Equal(t, "client writer", got)
	h.stopTimer()
	h.finish(true)
}

// newDroppingUpstream sends lead with a 200 and then drops the connection.
func newDroppingUpstream(t *testing.T, lead string) *timedUpstream {
	t.Helper()
	u := &timedUpstream{}
	u.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, lead)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		panic(http.ErrAbortHandler)
	}))
	t.Cleanup(u.srv.Close)
	return u
}

func TestFirstOutputDroppedStreamFailsOver(t *testing.T) {
	for _, path := range []string{"/v1/chat/completions", "/v1/messages"} {
		h, gw := firstOutputGateway(t, newDroppingUpstream(t, roleEvent), newTimedUpstream(t, 0, 0, roleEvent, textEvent+finishEvent), nil)
		shortDeadline(gw, 5*time.Second)
		sink := &logSink{}
		gw.requestOut = sink
		rec := streamChat(t, h, path)
		require.Equal(t, 200, rec.Code, "%s: %s", path, rec.Body.String())
		assert.Equal(t, "beta/b1", rec.Header().Get(headerRoutedModel), path)
		assert.Equal(t, "text/event-stream", rec.Header().Get("Content-Type"), path)
		assert.NotContains(t, rec.Body.String(), "error", path)
		line := sink.one(t)
		assert.Equal(t, float64(2), line["attempts"], path)
		assert.Equal(t, float64(0), line["promptTokens"], "%s: the dropped attempt reported no usage, so nothing is billed for it", path)
	}
}

func TestFirstOutputDroppedStreamWithoutASecondModel(t *testing.T) {
	for _, path := range []string{"/v1/chat/completions", "/v1/messages"} {
		up := newDroppingUpstream(t, roleEvent)
		h, gw := firstOutputGateway(t, up, up, func(rc *SmartRouterConfig) { rc.Tiers[0].Models = []string{"a1"} })
		shortDeadline(gw, 5*time.Second)
		rec := streamChat(t, h, path)
		assert.Equal(t, http.StatusBadGateway, rec.Code, "%s: %s", path, rec.Body.String())
		assert.Equal(t, "application/json", rec.Header().Get("Content-Type"), path)
		assert.NotContains(t, rec.Body.String(), "data:", path)
	}
}

// slowSiteShare feeds tool loops the samples of a site with an instant role event and slow tokens
// and of a fast one, and returns the percentage of steps on the fast one.
func slowSiteShare(loops int, signal, affinity, rule bool) int {
	slow := resolveCandidate{providerName: "alpha", upstreamModel: "a1"}
	fast := resolveCandidate{providerName: "beta", upstreamModel: "b1"}
	cands := []resolveCandidate{slow, fast}
	load := func(string) (int, int) { return 0, 0 }
	const steps, seeds = 8, 50
	onFast := 0
	for seed := int64(1); seed <= seeds; seed++ {
		b := newSmartBandit(smartAdaptiveCfg{latencyPct: 30, explorePct: 5})
		b.firstOutput = signal
		if !rule {
			b.slowGap = 1e9
		}
		b.rnd = newSmartRandom(seed)
		eligible := func(c resolveCandidate) bool {
			return !b.tooSlow("t", c, cands, func(resolveCandidate) bool { return true })
		}
		for l := 0; l < loops; l++ {
			stored := 0
			for s := 0; s < steps; s++ {
				order := b.order("t", cands, load)
				if affinity {
					order = smartAffinityOrder(stored, "t", order, eligible)
				}
				got := order[0]
				// Seconds. The first byte of the slow site is its role event.
				first := 36.0
				if !signal {
					first = 0.015
				}
				if got == fast {
					first = 0.9
					onFast++
				}
				reward := b.observe("t", got, false, first)
				b.mu.Lock()
				arm := b.armLocked("t", got)
				arm.aMilli += int64(reward * banditMilli)
				arm.nMilli += banditMilli
				b.mu.Unlock()
				stored = smartAffinityHash("t", got)
			}
		}
	}
	return onFast * 100 / (loops * steps * seeds)
}

// Affinity draws once per loop, not once per step, so a cold bandit learns about eight times slower.
func TestFirstOutputAffinityLeavesASlowSite(t *testing.T) {
	t.Parallel()
	for _, loops := range []int{12, 200} {
		for _, signal := range []bool{false, true} {
			t.Logf("%d loops, first-output signal=%v: affinity on %d%%, off %d%%, on without the slow-site rule %d%%", loops, signal,
				slowSiteShare(loops, signal, true, true), slowSiteShare(loops, signal, false, true), slowSiteShare(loops, signal, true, false))
		}
	}
	assert.Greater(t, slowSiteShare(200, true, true, true), 80)
	assert.Less(t, slowSiteShare(200, false, false, true), 70)
	assert.Greater(t, slowSiteShare(12, true, true, true), slowSiteShare(12, true, true, false), "the rule moves loops off the slow site")
}

func TestAffinityKeepsASiteThatIsOnlyABitSlower(t *testing.T) {
	t.Parallel()
	b := newSmartBandit(smartAdaptiveCfg{latencyPct: 30})
	b.firstOutput = true
	a, c := resolveCandidate{providerName: "a", upstreamModel: "m"}, resolveCandidate{providerName: "c", upstreamModel: "m"}
	cands := []resolveCandidate{a, c}
	all := func(resolveCandidate) bool { return true }
	seed := func(x, y float64) {
		b.arms = map[string]*smartArm{}
		b.armLocked("t", a).ttfbEWMA, b.armLocked("t", c).ttfbEWMA = x, y
	}
	seed(5.9, 2)
	assert.False(t, b.tooSlow("t", a, cands, all), "under three times")
	seed(1.2, 0.2)
	assert.False(t, b.tooSlow("t", a, cands, all), "the gap is under two seconds")
	seed(36, 2)
	assert.True(t, b.tooSlow("t", a, cands, all))
	assert.False(t, b.tooSlow("t", c, cands, all), "the best one stays")
	assert.False(t, b.tooSlow("t", a, cands, func(cand resolveCandidate) bool { return cand == a }), "no better candidate is eligible")
	b.firstOutput = false
	assert.False(t, b.tooSlow("t", a, cands, all))
}

// Reward simulation: two sites, 400 answers of 200 tokens each, one bandit per case.
func TestFirstOutputRewardSimulation(t *testing.T) {
	if os.Getenv("ROUTER_REPORT") == "" {
		t.Skip("set ROUTER_REPORT=1 for the report")
	}
	t.Parallel()
	a, c := resolveCandidate{providerName: "a", upstreamModel: "m"}, resolveCandidate{providerName: "c", upstreamModel: "m"}
	share := func(firstA, firstC, tokA, tokC float64, speed bool) int {
		b := newSmartBandit(smartAdaptiveCfg{latencyPct: 30, explorePct: 5})
		onC := 0
		for seed := int64(1); seed <= 20; seed++ {
			b.arms = map[string]*smartArm{}
			b.rnd = newSmartRandom(seed)
			cands := []resolveCandidate{a, c}
			load := func(string) (int, int) { return 0, 0 }
			for i := 0; i < 400; i++ {
				got := b.order("t", cands, load)[0]
				first, tok := firstA, tokA
				if got == c {
					first, tok = firstC, tokC
					onC++
				}
				if !speed {
					tok = 0
				}
				reward := b.observeSpeed("t", got, false, first, tok)
				b.mu.Lock()
				arm := b.armLocked("t", got)
				arm.aMilli += int64(reward * banditMilli)
				arm.nMilli += banditMilli
				b.mu.Unlock()
			}
		}
		return onC / 80
	}
	for _, tc := range []struct {
		name                       string
		firstA, firstC, tokA, tokC float64
	}{
		{"slow start (30 s against 1 s)", 30, 1, 0.01, 0.01},
		{"slow generation (10 against 100 tokens/s)", 1, 1, 0.1, 0.01},
		{"slow generation (50 against 100 tokens/s)", 1, 1, 0.02, 0.01},
		{"equal sites", 1, 1, 0.01, 0.01},
	} {
		t.Logf("%s: fast site share first-output only %d%%, with time per token %d%%", tc.name,
			share(tc.firstA, tc.firstC, tc.tokA, tc.tokC, false), share(tc.firstA, tc.firstC, tc.tokA, tc.tokC, true))
	}
}

func TestAffinitySlowSiteCountsTheWholeAnswer(t *testing.T) {
	t.Parallel()
	a, c := resolveCandidate{providerName: "a", upstreamModel: "m"}, resolveCandidate{providerName: "c", upstreamModel: "m"}
	cands := []resolveCandidate{a, c}
	tests := []struct {
		name         string
		a, c         smartArm
		aSlow, cSlow bool
	}{
		{"early thinking that ends late loses", smartArm{ttfbEWMA: 0.1, tokenEWMA: 0.2}, smartArm{ttfbEWMA: 5, tokenEWMA: 0.01}, true, false},
		{"faster writing does not save a start 30 s late", smartArm{ttfbEWMA: 30, tokenEWMA: 0.005}, smartArm{ttfbEWMA: 1, tokenEWMA: 0.006}, true, false},
		{"one unknown token time compares the start only", smartArm{ttfbEWMA: 0.1, tokenEWMA: 0.2}, smartArm{ttfbEWMA: 5}, false, true},
		{"no sample for the other site", smartArm{ttfbEWMA: 30, tokenEWMA: 0.2}, smartArm{}, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			b := newSmartBandit(smartAdaptiveCfg{latencyPct: 30})
			b.firstOutput = true
			for cand, want := range map[resolveCandidate]smartArm{a: tt.a, c: tt.c} {
				arm := b.armLocked("t", cand)
				arm.ttfbEWMA, arm.tokenEWMA = want.ttfbEWMA, want.tokenEWMA
			}
			all := func(resolveCandidate) bool { return true }
			assert.Equal(t, tt.aSlow, b.tooSlow("t", a, cands, all), "site a")
			assert.Equal(t, tt.cSlow, b.tooSlow("t", c, cands, all), "site c")
		})
	}
}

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

// deliveryLog is a client that records what reaches it, and when, relative to the upstream.
type deliveryLog struct {
	header  http.Header
	flushed chan struct{}
	events  []string
	mu      sync.Mutex
	once    sync.Once
	wrote   bool
}

func (d *deliveryLog) add(event string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.events = append(d.events, event)
}

func (d *deliveryLog) Header() http.Header { return d.header }

func (d *deliveryLog) WriteHeader(status int) {
	d.wrote = true
	var lines []string
	for k, v := range d.header {
		if k != "X-Request-Id" {
			lines = append(lines, fmt.Sprintf("%s=%v", k, v))
		}
	}
	sort.Strings(lines)
	d.add(fmt.Sprintf("header %d %s", status, strings.Join(lines, ";")))
}

func (d *deliveryLog) Write(b []byte) (int, error) {
	if !d.wrote {
		d.WriteHeader(http.StatusOK)
	}
	d.add("write " + string(b))
	return len(b), nil
}

func (d *deliveryLog) Flush() {
	d.add("flush")
	d.once.Do(func() { close(d.flushed) })
}

// recordDelivery streams one routed request whose upstream sends a role event, waits for the
// client to see it, and then sends the answer.
func recordDelivery(t *testing.T, mut func(*SmartRouterConfig)) []string {
	t.Helper()
	log := &deliveryLog{header: http.Header{}, flushed: make(chan struct{})}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, roleEvent)
		w.(http.Flusher).Flush()
		select {
		case <-log.flushed:
		case <-time.After(300 * time.Millisecond):
		}
		log.add("upstream sends the answer")
		_, _ = io.WriteString(w, textEvent+finishEvent)
	}))
	t.Cleanup(up.Close)
	b := &routerBackend{srv: up}
	cfg := routerTestConfig(b, b, b, []SmartRouterTier{{Name: "t0", MinScore: 0, Models: []string{"a1", "b1"}}})
	cfg.SmartRouters[routerName].FirstByteTimeout = "5s"
	if mut != nil {
		mut(cfg.SmartRouters[routerName])
	}
	h, _ := buildRouterGateway(t, cfg)
	h.ServeHTTP(log, newUnifiedRequest(t, http.MethodPost, "/v1/chat/completions", "sk-alice", map[string]any{
		"model": routerName, "stream": true, "messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}))
	return log.events
}
