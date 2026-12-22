package traefikllmgateway

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// leavingClient cancels its request once a write holds marker; failAfter also breaks later writes.
type leavingClient struct {
	*httptest.ResponseRecorder
	cancel    context.CancelFunc
	marker    string
	failAfter bool
	left      bool
}

func (c *leavingClient) Write(b []byte) (int, error) {
	if c.left && c.failAfter {
		return 0, errors.New("broken pipe")
	}
	n, err := c.ResponseRecorder.Write(b)
	if strings.Contains(c.Body.String(), c.marker) {
		c.left = true
		c.cancel()
	}
	return n, err
}

type leaveResult struct {
	line    map[string]any
	outcome string
	cand    int
	samples int64
}

// leave streams one routed request and lets the client go at marker. The upstream holds rest back.
func leave(t *testing.T, providerType, path, lead, rest, marker string, failAfter bool) leaveResult {
	t.Helper()
	up := newTimedUpstream(t, 0, 200*time.Millisecond, lead, rest)
	h, gw := firstOutputGateway(t, up, up, func(rc *SmartRouterConfig) {
		rc.Tiers[0].Models = []string{"a1"}
		rc.Selection = smartSelectionAdaptive
		rc.Classifier = smartClassifierV2
		rc.Session = &SmartRouterSessionConfig{Enabled: true}
	})
	// The provider type changes only the wire format that the adapter reads.
	if providerType != providerTypeOpenAI {
		cfg := *gw.cfg.Providers["alpha"]
		cfg.Type = providerType
		gw.cfg.Providers["alpha"] = &cfg
		adapters, err := buildAdapters(gw.cfg)
		require.NoError(t, err)
		gw.registry.adapters = adapters
	}
	gw.routerSessions = newRouterSessions(nil, syncSpawn, time.Now, nil)
	gw.limiter.spawn = syncSpawn
	sink := &logSink{}
	gw.requestOut = sink

	req := newUnifiedRequest(t, http.MethodPost, path, "sk-alice", map[string]any{
		"model": routerName, "stream": true, "max_tokens": 100, "metadata": map[string]any{"user_id": "u"},
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	ctx, cancel := context.WithCancel(req.Context())
	defer cancel()
	client := &leavingClient{ResponseRecorder: httptest.NewRecorder(), cancel: cancel, marker: marker, failAfter: failAfter}
	h.ServeHTTP(client, req.WithContext(ctx))
	require.True(t, client.left, "the marker never reached the client: %s", client.Body.String())

	out := leaveResult{line: sink.one(t), cand: onlySession(t, gw).cand}
	_, outcomes := gw.routerStats.extraSnapshot()
	for k := range outcomes {
		out.outcome = k.outcome
	}
	v, ok := gw.limiter.storeGetMulti([]string{routerBanditKeyFor(routerName, "t0", smartArmHash(resolveCandidate{providerName: "alpha", upstreamModel: "a1"}), "n2", bucketFor(gw.limiter.now(), windowHour))})
	require.True(t, ok)
	out.samples = v[0]
	return out
}

const (
	openAIFinish = `data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n"
	openAITail   = `data: {"choices":[],"usage":{"prompt_tokens":7,"completion_tokens":1}}` + "\n\ndata: [DONE]\n\n"

	anthropicLead = "event: message_start\ndata: " + `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"a1","content":[],"usage":{"input_tokens":7,"output_tokens":0}}}` + "\n\n" +
		"event: content_block_start\ndata: " + `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n" +
		"event: content_block_delta\ndata: " + `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}` + "\n\n"
	anthropicFinish = "event: content_block_stop\ndata: " + `{"type":"content_block_stop","index":0}` + "\n\n" +
		"event: message_delta\ndata: " + `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}` + "\n\n"
	anthropicTail = "event: message_stop\ndata: " + `{"type":"message_stop"}` + "\n\n"

	geminiFinish = `data: {"candidates":[{"content":{"parts":[{"text":"hi"}],"role":"model"},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":7,"candidatesTokenCount":1}}` + "\n\n"
)

var leaveCases = []struct {
	name, provider, path, lead, rest, marker string
}{
	{"openai", providerTypeOpenAI, "/v1/chat/completions", textEvent + openAIFinish, openAITail, `"finish_reason":"stop"`},
	{"anthropic to chat", providerTypeAnthropic, "/v1/chat/completions", anthropicLead + anthropicFinish, anthropicTail, `"finish_reason":"stop"`},
	{"anthropic passthrough", providerTypeAnthropic, "/v1/messages", anthropicLead + anthropicFinish, anthropicTail, `"stop_reason":"end_turn"`},
	{"gemini", providerTypeGemini, "/v1/chat/completions", geminiFinish, ": end\n\n", `"finish_reason":"stop"`},
	{"messages translated", providerTypeOpenAI, "/v1/messages", textEvent + openAIFinish + openAITail, "", `"stop_reason":"end_turn"`},
}

func TestClientLeavesAfterTheFinishReason(t *testing.T) {
	for _, tc := range leaveCases {
		for _, failAfter := range []bool{false, true} {
			got := leave(t, tc.provider, tc.path, tc.lead, tc.rest, tc.marker, failAfter)
			name := tc.name
			assert.Equal(t, outcomeOK, got.line["outcome"], name)
			assert.Equal(t, true, got.line["clientCanceled"], "%s: the log still says who left", name)
			assert.Nil(t, got.line["streamCut"], name)
			assert.Equal(t, routerOutcomeOK, got.outcome, name)
			assert.Greater(t, got.cand, smartAffinityNone, "%s: affinity keeps the model", name)
			assert.Equal(t, int64(banditMilli), got.samples, "%s: one bandit sample", name)
			assert.Positive(t, got.line["promptTokens"], "%s: billed as before", name)
		}
	}
}

func TestClientLeavesBeforeTheFinishReason(t *testing.T) {
	for _, tc := range []struct{ name, provider, path, lead, rest, marker string }{
		{"openai", providerTypeOpenAI, "/v1/chat/completions", textEvent, openAIFinish + openAITail, `"content":"hi"`},
		{"anthropic passthrough", providerTypeAnthropic, "/v1/messages", anthropicLead, anthropicFinish + anthropicTail, `"text":"hi"`},
		{"messages translated", providerTypeOpenAI, "/v1/messages", textEvent, openAIFinish + openAITail, `"text":"hi"`},
	} {
		got := leave(t, tc.provider, tc.path, tc.lead, tc.rest, tc.marker, false)
		assert.Equal(t, outcomeCanceled, got.line["outcome"], tc.name)
		assert.Equal(t, routerOutcomeError, got.outcome, tc.name)
		assert.Zero(t, got.samples, tc.name)
	}
}

func TestSentFinish(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		openAIFinish:    "stop",
		anthropicFinish: "end_turn",
		`data: {"choices":[{"finish_reason":null}]}` + "\n\n" + openAIFinish:                          "stop",
		`data: {"choices":[{"delta":{"content":"\"finish_reason\":\"stop\""},"finish_reason":null}]}`: "",
		`{"type":"message_start","message":{"stop_reason":null}}`:                                     "",
	} {
		assert.Equal(t, want, sentFinishReason([]byte(in)), in)
	}
}
