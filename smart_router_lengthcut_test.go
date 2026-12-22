package traefikllmgateway

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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
