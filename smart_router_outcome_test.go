package traefikllmgateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	openAIStreamLength = "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":\"\"},\"finish_reason\":null}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{\"content\":\"hello\"},\"finish_reason\":null}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"length\"}]}\n\n" +
		"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":4,\"completion_tokens\":700}}\n\ndata: [DONE]\n\n"
	openAIStreamEmpty = "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":\"\"},\"finish_reason\":null}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":4,\"completion_tokens\":0}}\n\ndata: [DONE]\n\n"
	openAIStreamTool = "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":null,\"tool_calls\":[{\"index\":0,\"id\":\"c\",\"function\":{\"name\":\"f\",\"arguments\":\"\"}}]},\"finish_reason\":null}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n" +
		"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":4,\"completion_tokens\":9}}\n\ndata: [DONE]\n\n"
	anthropicStreamHead = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"usage\":{\"input_tokens\":5}}}\n\n"
	geminiTextLength    = "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"hi\"}]},\"finishReason\":\"MAX_TOKENS\"}],\"usageMetadata\":{\"promptTokenCount\":3,\"candidatesTokenCount\":9}}\n\n"
	geminiNoText        = "data: {\"candidates\":[{\"content\":{\"parts\":[]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":3,\"candidatesTokenCount\":0}}\n\n"
)

func anthropicStream(text, stop string) string {
	body := anthropicStreamHead
	if text != "" {
		body += "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"" + text + "\"}}\n\n"
	}
	return body + "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"" + stop + "\"},\"usage\":{\"output_tokens\":9}}\n\n" +
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
}

func streamFlags(t *testing.T, kind, body string) (bool, bool) {
	t.Helper()
	rec := httptest.NewRecorder()
	var u usage
	var err error
	switch kind {
	case "openai":
		u, err = (&openaiAdapter{}).forwardStream(rec, strings.NewReader(body), false)
	case "anthropic":
		u, err = (&anthropicAdapter{}).forwardStream(rec, strings.NewReader(body), "m", false)
	default:
		u, err = (&geminiAdapter{}).forwardStream(rec, strings.NewReader(body), "m", false)
	}
	require.NoError(t, err)
	return u.finishLength, u.emptyOutput
}

func TestUsageFinishLengthStream(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, kind, body     string
		wantLength, wantNone bool
	}{
		{"openai length", "openai", openAIStreamLength, true, false},
		{"openai empty", "openai", openAIStreamEmpty, false, true},
		{"openai tool call", "openai", openAIStreamTool, false, false},
		{"anthropic length", "anthropic", anthropicStream("hello", "max_tokens"), true, false},
		{"anthropic end_turn", "anthropic", anthropicStream("hello", "end_turn"), false, false},
		{"anthropic empty", "anthropic", anthropicStream("", "end_turn"), false, true},
		{"gemini length", "gemini", geminiTextLength, true, false},
		{"gemini empty", "gemini", geminiNoText, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			length, empty := streamFlags(t, tt.kind, tt.body)
			assert.Equal(t, tt.wantLength, length, "finishLength")
			assert.Equal(t, tt.wantNone, empty, "emptyOutput")
		})
	}
}

func TestUsageFinishLengthStreamCutShortSetsNothing(t *testing.T) {
	t.Parallel()
	cut := "data: {\"choices\":[{\"delta\":{\"content\":\"hel\"},\"finish_reason\":null}]}\n\n"
	u, err := (&openaiAdapter{}).forwardStream(httptest.NewRecorder(), strings.NewReader(cut), false)
	require.ErrorIs(t, err, errStreamTruncated, "a stream without a finish reason is a cut connection")
	assert.False(t, u.finishLength)
	assert.False(t, u.emptyOutput, "a cut connection is not an empty answer")
}

func jsonResponse(body string) *http.Response {
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body))}
}

func TestUsageEmptyOutput(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, kind, body     string
		wantLength, wantNone bool
	}{
		{"openai text", "openai", successRespBody, false, false},
		{"openai null content", "openai", `{"choices":[{"message":{"role":"assistant","content":null},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1}}`, false, true},
		{"openai blank content", "openai", `{"choices":[{"message":{"role":"assistant","content":""},"finish_reason":"stop"}]}`, false, true},
		{"openai tool call", "openai", `{"choices":[{"message":{"role":"assistant","content":null,"tool_calls":[{"id":"c"}]},"finish_reason":"tool_calls"}]}`, false, false},
		{"openai filtered", "openai", `{"choices":[{"message":{"role":"assistant","content":null},"finish_reason":"content_filter"}]}`, false, false},
		{"openai length", "openai", `{"choices":[{"message":{"role":"assistant","content":"cut"},"finish_reason":"length"}]}`, true, false},
		{"openai embeddings body", "openai", `{"data":[{"embedding":[0.1]}],"usage":{"prompt_tokens":3}}`, false, false},
		{"anthropic text", "anthropic", `{"id":"m","stop_reason":"end_turn","content":[{"type":"text","text":"hi"}],"usage":{"input_tokens":3,"output_tokens":1}}`, false, false},
		{"anthropic empty", "anthropic", `{"id":"m","stop_reason":"end_turn","content":[],"usage":{"input_tokens":3,"output_tokens":0}}`, false, true},
		{"anthropic max_tokens", "anthropic", `{"id":"m","stop_reason":"max_tokens","content":[{"type":"text","text":"hi"}],"usage":{"input_tokens":3,"output_tokens":1}}`, true, false},
		{"gemini text", "gemini", `{"candidates":[{"content":{"parts":[{"text":"hi"}]},"finishReason":"STOP"}]}`, false, false},
		{"gemini empty", "gemini", `{"candidates":[{"content":{"parts":[]},"finishReason":"STOP"}]}`, false, true},
		{"gemini blocked prompt", "gemini", `{"candidates":[],"promptFeedback":{"blockReason":"SAFETY"}}`, false, false},
		{"gemini max tokens", "gemini", `{"candidates":[{"content":{"parts":[{"text":"hi"}]},"finishReason":"MAX_TOKENS"}]}`, true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rec := httptest.NewRecorder()
			var u usage
			var err error
			switch tt.kind {
			case "openai":
				u, err = (&openaiAdapter{}).forwardJSON(rec, jsonResponse(tt.body))
			case "anthropic":
				u, err = (&anthropicAdapter{}).forwardJSON(rec, jsonResponse(tt.body), "m")
			default:
				u, err = (&geminiAdapter{}).forwardJSON(rec, jsonResponse(tt.body), "m")
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantLength, u.finishLength, "finishLength")
			assert.Equal(t, tt.wantNone, u.emptyOutput, "emptyOutput")
		})
	}
}

func TestUsageFlagsLeaveBillingUntouched(t *testing.T) {
	t.Parallel()
	u := withAnswerFlags(usage{prompt: 3, completion: 5}, "length", false)
	assert.Equal(t, int64(8), u.total())
	assert.True(t, u.finishLength)
	assert.True(t, u.emptyOutput)
	assert.Equal(t, usage{prompt: 3}, withAnswerFlags(usage{prompt: 3}, "", false), "no finish reason, no flags")
}

func TestBadResultRules(t *testing.T) {
	t.Parallel()
	free := &routerPlan{}
	capped := &routerPlan{maxTokensSet: true}
	cut := func(completion int64) usage { return usage{completion: completion, finishLength: true} }
	assert.True(t, free.badResult(cut(10), nil, false), "no client max_tokens: any length cut is bad")
	assert.False(t, capped.badResult(cut(100), nil, false), "a small client cap cut is the client's choice")
	assert.True(t, capped.badResult(cut(512), nil, false), "512 tokens is the threshold")
	assert.False(t, capped.badResult(cut(511), nil, false))
	assert.True(t, capped.badResult(usage{emptyOutput: true}, nil, false))
	assert.True(t, capped.badResult(usage{}, errors.New("reset"), true), "failure after the first byte is bad")
	assert.False(t, capped.badResult(usage{}, errors.New("refused"), false), "failure before any byte is an error, not bad")
	assert.False(t, capped.badResult(usage{completion: 9}, nil, false))
}

func TestBadResultIgnoresCallerEndedAttempts(t *testing.T) {
	t.Parallel()
	p := &routerPlan{}
	assert.False(t, p.badResult(usage{}, context.Canceled, true), "client cancel after headers is not the model's fault")
	assert.False(t, p.badResult(usage{}, fmt.Errorf("copy: %w", context.Canceled), true))
	assert.False(t, p.badResult(usage{}, errRequestBuildFailed, true))
	assert.True(t, p.badResult(usage{}, &providerHTTPError{status: http.StatusBadGateway}, true), "upstream 5xx after headers is bad")
	assert.False(t, p.badResult(usage{}, &providerHTTPError{status: http.StatusBadGateway}, false))
}

func TestChunkHelpers(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "length", chunkFinishReason([]byte(`{"choices":[{"delta":{},"finish_reason":"length"}]}`)))
	assert.Equal(t, "stop", chunkFinishReason([]byte(`{"choices":[{"finish_reason": "stop"}]}`)))
	assert.Equal(t, "", chunkFinishReason([]byte(`{"choices":[{"finish_reason":null}]}`)))
	assert.Equal(t, "", chunkFinishReason([]byte(`{"choices":[]}`)))
	assert.True(t, chunkHasOutput([]byte(`{"choices":[{"delta":{"content":"x"}}]}`)))
	assert.True(t, chunkHasOutput([]byte(`{"choices":[{"delta":{"content": "x"}}]}`)))
	assert.False(t, chunkHasOutput([]byte(`{"choices":[{"delta":{"role":"assistant","content":""}}]}`)))
	assert.False(t, chunkHasOutput([]byte(`{"choices":[{"delta":{"content":null,"tool_calls":null}}]}`)))
	assert.False(t, chunkHasOutput([]byte(`{"choices":[{"delta":{"tool_calls":[]}}]}`)))
	assert.True(t, chunkHasOutput([]byte(`{"choices":[{"delta":{"content":"","tool_calls":[{"index":0}]}}]}`)))
	assert.True(t, chunkHasOutput([]byte(`{"choices":[{"delta":{"content":"a \"x\":1"}}]}`)), "escaped quotes inside text must not break the scan")
	assert.False(t, chunkHasOutput([]byte(`{"choices":[{"delta":{"content":""}}],"note":"\"content\":\"x\""}`)), "a key inside an escaped string is not a key")
	assert.True(t, smartJSONEmpty([]byte(` null `)))
	assert.True(t, smartJSONEmpty(nil))
	assert.False(t, smartJSONEmpty([]byte(`"x"`)))
}

func outcomeGateway(t *testing.T, body string) (http.Handler, *Gateway) {
	t.Helper()
	a := newRouterBackend(200, body)
	b := newRouterBackend(200, body)
	c := newRouterBackend(200, body)
	t.Cleanup(func() { closeBackends(a, b, c) })
	cfg := routerTestConfig(a, b, c, threeTiers())
	cfg.Metrics = &MetricsConfig{Enabled: true}
	return buildRouterGateway(t, cfg)
}

func outcomeCount(gw *Gateway, outcome string) int64 {
	_, outs := gw.routerStats.extraSnapshot()
	var n int64
	for k, v := range outs {
		if k.outcome == outcome {
			n += v
		}
	}
	return n
}

func TestOutcomeCountersBad(t *testing.T) {
	cut := func(completion string) string {
		return `{"id":"x","choices":[{"index":0,"message":{"role":"assistant","content":"partial"},"finish_reason":"length"}],"usage":{"prompt_tokens":3,"completion_tokens":` + completion + `}}`
	}
	tests := []struct {
		extra      map[string]any
		name, body string
		wantBad    int64
	}{
		{name: "cut with no client cap", body: cut("20"), wantBad: 1},
		{name: "cut at a long answer", body: cut("600"), extra: map[string]any{"max_tokens": 700}, wantBad: 1},
		{name: "cut by a small client cap", body: cut("20"), extra: map[string]any{"max_tokens": 20}},
		{name: "empty answer", body: `{"choices":[{"message":{"role":"assistant","content":""},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":0}}`, wantBad: 1},
		{name: "normal answer", body: successRespBody},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, gw := outcomeGateway(t, tt.body)
			rec := routerChat(t, h, routerName, "hi", tt.extra)
			require.Equal(t, 200, rec.Code, rec.Body.String())
			assert.Equal(t, tt.wantBad, outcomeCount(gw, routerOutcomeBad))
			if tt.wantBad == 0 {
				assert.Equal(t, int64(1), outcomeCount(gw, routerOutcomeOK))
			} else {
				assert.Zero(t, outcomeCount(gw, routerOutcomeOK), "bad replaces ok")
			}
		})
	}
}

func TestOutcomeBadDoesNotChangeRouting(t *testing.T) {
	h, gw := outcomeGateway(t, `{"choices":[{"message":{"role":"assistant","content":""},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":0}}`)
	for i := 0; i < 3; i++ {
		rec := routerChat(t, h, routerName, "hi", nil)
		assert.Equal(t, "t0", rec.Header().Get(headerRouterTier), "bad outcomes alone never move the tier")
	}
	assert.Equal(t, int64(3), outcomeCount(gw, routerOutcomeBad))
}

const emptyAnswerBody = `{"choices":[{"message":{"role":"assistant","content":""},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":0}}`

func cachedRouterGateway(t *testing.T, body string) (http.Handler, *Gateway, *routerBackend) {
	t.Helper()
	a := newRouterBackend(200, body)
	b := newRouterBackend(200, body)
	c := newRouterBackend(200, body)
	t.Cleanup(func() { closeBackends(a, b, c) })
	cfg := routerTestConfig(a, b, c, threeTiers())
	cfg.SmartRouters[routerName].Calibration = &SmartRouterCalibrationConfig{Mode: smartCalibShadow}
	cfg.Redis = &RedisConfig{Address: newBehavioralRedisServer(t).Addr().String()}
	cfg.Cache = CacheConfig{Enabled: true, TTL: "1m"}
	h, gw := buildRouterGateway(t, cfg)
	gw.limiter.spawn = syncSpawn
	return h, gw, a
}

func TestRouterCache_BadAnswerIsNotStored(t *testing.T) {
	h, _, a := cachedRouterGateway(t, emptyAnswerBody)
	for i := 0; i < 2; i++ {
		rec := routerChat(t, h, routerName, "hi", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal(t, "miss", rec.Header().Get("X-Llmgw-Cache"))
	}
	assert.Equal(t, int64(2), a.count())
}

func TestRouterCache_HitAddsNoCalibrationSample(t *testing.T) {
	h, gw, _ := cachedRouterGateway(t, successRespBody)
	routerChat(t, h, routerName, "hi", nil)
	rec := routerChat(t, h, routerName, "hi", nil)
	require.Equal(t, "hit", rec.Header().Get("X-Llmgw-Cache"))
	v, ok := gw.limiter.storeGetMulti([]string{routerCalibKeyFor(routerName, "t0", "n", bucketFor(gw.limiter.now(), windowHour))})
	require.True(t, ok)
	assert.Equal(t, []int64{1}, v)
}

func TestShadowMatrix_UsesClassifiedTierOnDowngrade(t *testing.T) {
	gw, _ := calibGateway(t, nil)
	gw.cfg.Metrics = &MetricsConfig{Enabled: true}
	plan := &routerPlan{router: routerName, reason: smartReasonSaturated, startTier: "t0", downgradedFrom: "t1", shadowTier: "t1", entries: []routerPlanEntry{{tier: "t0"}}}
	gw.recordRouterAttempt(plan, 0, cacheEndpointChat, nil)
	shadow, _ := gw.routerStats.extraSnapshot()
	assert.Equal(t, map[routerShadowKey]int64{{router: routerName, live: "t1", shadow: "t1"}: 1}, shadow)
}

func TestFunctionCallAndRefusalCountAsOutput(t *testing.T) {
	for name, data := range map[string]string{
		"function_call": `{"choices":[{"delta":{"function_call":{"name":"f","arguments":""}}}]}`,
		"refusal":       `{"choices":[{"delta":{"refusal":"no"}}]}`,
	} {
		t.Run("stream "+name, func(t *testing.T) { assert.True(t, chunkHasOutput([]byte(data))) })
	}
	for name, message := range map[string]string{
		"function_call": `{"content":null,"function_call":{"name":"f","arguments":"{}"}}`,
		"refusal":       `{"content":null,"refusal":"no"}`,
	} {
		t.Run(name, func(t *testing.T) {
			h, gw := outcomeGateway(t, `{"choices":[{"message":`+message+`,"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2}}`)
			require.Equal(t, http.StatusOK, routerChat(t, h, routerName, "hi", nil).Code)
			assert.Zero(t, outcomeCount(gw, routerOutcomeBad))
		})
	}
}

const lengthCutMidWord = "midword"

func cutBody(completion int, content string) string {
	return `{"id":"c","object":"chat.completion","model":"shared","choices":[{"index":0,"message":{"role":"assistant","content":"` + content +
		`"},"finish_reason":"length"}],"usage":{"prompt_tokens":3,"completion_tokens":` + strconv.Itoa(completion) + `}}`
}

// lengthCutGateway serves body from the two lower tiers; lengthCutMidWord routes to t1.
func lengthCutGateway(t *testing.T, body string, neutral *bool) (http.Handler, *Gateway) {
	t.Helper()
	a := newRouterBackend(200, body)
	b := newRouterBackend(200, body)
	c := newRouterBackend(200, successRespBody)
	t.Cleanup(func() { closeBackends(a, b, c) })
	cfg := routerTestConfig(a, b, c, threeTiers())
	cfg.Metrics = &MetricsConfig{Enabled: true}
	rc := cfg.SmartRouters[routerName]
	rc.Classifier = smartClassifierV2
	rc.Selection = smartSelectionAdaptive
	rc.Calibration = &SmartRouterCalibrationConfig{Mode: smartCalibShadow}
	rc.Session = &SmartRouterSessionConfig{Enabled: true}
	rc.KeywordRules = []SmartRouterKeywordRule{{Tier: "t1", Keywords: []string{lengthCutMidWord}}}
	rc.CapCutNeutral = neutral
	h, gw := buildRouterGateway(t, cfg)
	gw.limiter.spawn = syncSpawn
	gw.routerSessions = newRouterSessions(nil, syncSpawn, time.Now, nil)
	return h, gw
}

func lengthCutExtra(cap int) map[string]any {
	extra := map[string]any{"metadata": map[string]any{"user_id": "u"}}
	if cap > 0 {
		extra["max_tokens"] = cap
	}
	return extra
}

// tierAfterCut answers one mid ask with body, then returns the tier of the next ask.
func tierAfterCut(t *testing.T, body string, cap int, neutral *bool) string {
	t.Helper()
	h, _ := lengthCutGateway(t, body, neutral)
	rec := routerChat(t, h, routerName, lengthCutMidWord, lengthCutExtra(cap))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "t1", rec.Header().Get(headerRouterTier))
	rec = routerChat(t, h, routerName, "hello again", lengthCutExtra(cap))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	return rec.Header().Get(headerRouterTier)
}

func TestCapCutDoesNotPinHigher(t *testing.T) {
	body := cutBody(1500, "part")
	clean := tierAfterCut(t, successRespBody, 1500, nil)
	require.Equal(t, "t1", clean, "a good mid answer keeps the next ask on mid")
	assert.Equal(t, clean, tierAfterCut(t, body, 1500, nil), "the cut says that the cap is small")
	assert.Equal(t, "t2", tierAfterCut(t, body, 1500, new(bool)), "the off value restores the pin")
}

func TestLengthCutStillBad(t *testing.T) {
	off := new(bool)
	for _, neutral := range []*bool{nil, off} {
		assert.Equal(t, "t2", tierAfterCut(t, cutBody(1500, "part"), 0, neutral), "no client cap")
		assert.Equal(t, "t2", tierAfterCut(t, cutBody(8192, "part"), 32000, neutral), "cut far below the client cap")
		assert.Equal(t, "t2", tierAfterCut(t, cutBody(1500, ""), 1500, neutral), "empty answer with a cap")
		assert.Equal(t, "t2", tierAfterCut(t, cutBody(10, ""), 0, neutral), "empty answer without a cap")
	}
}

// capCutSamples returns the bandit and calibration counters of t0, the outcome
// label and the stored affinity after one score-routed request.
func capCutSamples(t *testing.T, completion, cap int, neutral *bool) ([]int64, string, int) {
	t.Helper()
	h, gw := lengthCutGateway(t, cutBody(completion, "part"), neutral)
	rec := routerChat(t, h, routerName, "hi", lengthCutExtra(cap))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	bucket := bucketFor(gw.limiter.now(), windowHour)
	hash := smartArmHash(resolveCandidate{providerName: "alpha", upstreamModel: "a1"})
	v, ok := gw.limiter.storeGetMulti([]string{
		routerBanditKeyFor(routerName, "t0", hash, "n2", bucket),
		routerCalibKeyFor(routerName, "t0", "n", bucket),
		routerCalibKeyFor(routerName, "t0", "bad", bucket),
	})
	require.True(t, ok)
	_, outcomes := gw.routerStats.extraSnapshot()
	require.Len(t, outcomes, 1)
	label := ""
	for k := range outcomes {
		label = k.outcome
	}
	return v, label, onlySession(t, gw).cand
}

func TestCapCutTeachesNothing(t *testing.T) {
	for _, completion := range []int{40, 1500} {
		v, label, cand := capCutSamples(t, completion, completion, nil)
		assert.Equal(t, []int64{0, 0, 0}, v, "no bandit or calibration sample at %d", completion)
		assert.Equal(t, routerOutcomeOK, label)
		assert.NotZero(t, cand, "the conversation keeps its model")
	}

	v, label, cand := capCutSamples(t, 1500, 1500, new(bool))
	assert.Equal(t, []int64{banditMilli, 1, 1}, v)
	assert.Equal(t, routerOutcomeBad, label)
	assert.Zero(t, cand)

	v, label, _ = capCutSamples(t, 40, 40, new(bool))
	assert.Equal(t, []int64{banditMilli, 1, 0}, v, "today a short cut is a success sample")
	assert.Equal(t, routerOutcomeOK, label)
}

// The Messages route always carries a cap, and max_output_tokens is one more spelling of it.
func TestCapCutCapSpellings(t *testing.T) {
	for _, key := range []string{"max_tokens", "max_completion_tokens", "max_output_tokens"} {
		h, gw := lengthCutGateway(t, cutBody(1500, "part"), nil)
		rec := routerChat(t, h, routerName, "hi", map[string]any{key: 1500, "metadata": map[string]any{"user_id": "u"}})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Zero(t, onlySession(t, gw).pin, key)
	}

	h, gw := lengthCutGateway(t, cutBody(1500, "part"), nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, newUnifiedRequest(t, http.MethodPost, "/v1/messages", "sk-alice", map[string]any{
		"model": routerName, "max_tokens": 1500, "metadata": map[string]any{"user_id": "u"},
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Zero(t, onlySession(t, gw).pin, "messages route")
}

func TestClientCapCut(t *testing.T) {
	t.Parallel()
	p := &routerPlan{maxTokensSet: true, clientCap: 1500}
	cut := func(completion int64) usage { return usage{completion: completion, finishLength: true} }
	assert.True(t, p.clientCapCut(cut(1500)))
	assert.True(t, p.clientCapCut(cut(1350)), "providers count the cap slightly differently")
	assert.False(t, p.clientCapCut(cut(1349)))
	assert.False(t, p.clientCapCut(cut(0)), "no usage, no proof")
	assert.False(t, p.clientCapCut(usage{completion: 1500}), "not a length cut")
	assert.False(t, p.clientCapCut(usage{completion: 1500, finishLength: true, emptyOutput: true}))
	assert.False(t, (&routerPlan{}).clientCapCut(cut(4096)), "a cap that the gateway set is not the client's")
	assert.False(t, p.badResult(cut(1500), nil, false))
}
