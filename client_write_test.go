package traefikllmgateway

import (
	"io"
	"net/http"
	"net/http/httptest"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// brokenPipeWriter fails every body write, as a client that went away does.
type brokenPipeWriter struct{ *recordingWriter }

func (brokenPipeWriter) Write([]byte) (int, error) { return 0, syscall.EPIPE }

func TestClientWriteFailure_CountsNothingAgainstTheProvider(t *testing.T) {
	stream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(stream.Close)

	for name, streaming := range map[string]bool{"non-stream": false, "stream": true} {
		t.Run(name, func(t *testing.T) {
			a := newRouterBackend(200, successRespBody)
			b := newRouterBackend(200, successRespBody)
			c := newRouterBackend(200, successRespBody)
			t.Cleanup(func() { closeBackends(a, b, c) })
			conf := routerTestConfig(a, b, c, threeTiers())
			conf.SmartRouters[routerName].Selection = smartSelectionAdaptive
			conf.SmartRouters[routerName].Calibration = &SmartRouterCalibrationConfig{Mode: smartCalibShadow}
			enabled := true
			conf.Failover = FailoverConfig{Enabled: &enabled}
			if streaming {
				conf.Providers["alpha"].BaseURL = stream.URL
			}
			h, gw := buildRouterGateway(t, conf)
			gw.limiter.spawn = syncSpawn

			body := map[string]any{"model": routerName, "stream": streaming, "messages": []any{map[string]any{"role": "user", "content": "hi"}}}
			for i := 0; i < requestBreakerFailureThreshold; i++ {
				h.ServeHTTP(brokenPipeWriter{newRecordingWriter()}, newUnifiedRequest(t, http.MethodPost, "/v1/chat/completions", "sk-alice", body))
			}

			assert.True(t, gw.failoverHealth.healthy("alpha"))
			state := gw.failoverHealth.stateFor("alpha")
			assert.Zero(t, state.consecutiveFailures)
			bucket := bucketFor(gw.limiter.now(), windowHour)
			hash := smartArmHash(resolveCandidate{providerName: "alpha", upstreamModel: "a1"})
			v, ok := gw.limiter.storeGetMulti([]string{
				routerBanditKeyFor(routerName, "t0", hash, "n2", bucket),
				routerCalibKeyFor(routerName, "t0", "n", bucket),
				routerCalibKeyFor(routerName, "t0", "bad", bucket),
			})
			require.True(t, ok)
			assert.Equal(t, []int64{0, 0, 0}, v, "no bandit sample, calibration sample or bad answer")
		})
	}
}
