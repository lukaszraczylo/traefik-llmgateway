package traefikllmgateway

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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
