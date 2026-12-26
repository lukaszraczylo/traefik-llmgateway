package traefikllmgateway

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAudit_MultipartPartDisposition(t *testing.T) {
	var got []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"text":"ok"}`))
	}))
	defer srv.Close()
	gw := newMediaTestGateway(t, newMediaTestConfig(srv.URL, "cheap"))

	const cd = "Content-Disposition: "
	tests := []struct {
		name, headers string
		status        int
	}{
		{"attachment", cd + `attachment; name="model"`, http.StatusBadRequest},
		{"two headers", cd + "form-data; name=\"x\"\r\n" + cd + `form-data; name="model"`, http.StatusBadRequest},
		{"name star", cd + `form-data; name="model"; name*=utf-8''x`, http.StatusBadRequest},
		{"name star on another part", cd + `form-data; name="extra"; name*=utf-8''model`, http.StatusBadRequest},
		{"name star continuation", cd + `form-data; name="x"; NAME*0=mod; name*1=el`, http.StatusBadRequest},
		{"no header", "Content-Type: text/plain", http.StatusBadRequest},
		{"empty name", cd + `form-data; name=""`, http.StatusBadRequest},
		{"unparseable", cd + `form-data; name="a"; name="model"`, http.StatusBadRequest},
		{"filename star", cd + `form-data; name="extra"; filename*=utf-8''a%20b.wav`, http.StatusOK},
		{"quoted name star text", cd + `form-data; name="extra"; filename="a; name*=b.wav"`, http.StatusOK},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got = nil
			body := "--B\r\n" + cd + "form-data; name=\"model\"\r\n\r\ncheap\r\n" +
				"--B\r\n" + tc.headers + "\r\n\r\nexpensive\r\n--B--\r\n"
			req := httptest.NewRequest(http.MethodPost, audioTranscriptionsPath, bytes.NewReader([]byte(body)))
			req.Header.Set("Content-Type", "multipart/form-data; boundary=B")
			req.Header.Set("Authorization", "Bearer sk-alice")
			rec := httptest.NewRecorder()
			gw.ServeHTTP(rec, req)
			require.Equal(t, tc.status, rec.Code, rec.Body.String())
			if tc.status == http.StatusOK {
				assert.Equal(t, body, string(got), "the body must be replayed byte for byte")
			} else {
				assert.Nil(t, got, "a refused body must not reach the upstream")
			}
		})
	}
}

func TestAudit_UnknownModelWarnIsShortened(t *testing.T) {
	// warnedModels is process-global, so this test does not run in parallel.
	warnedModelsMu.Lock()
	prevWarned, prevCapNotified := warnedModels, warnCapNotified
	warnedModels, warnCapNotified = map[string]bool{}, false
	warnedModelsMu.Unlock()
	t.Cleanup(func() {
		warnedModelsMu.Lock()
		warnedModels, warnCapNotified = prevWarned, prevCapNotified
		warnedModelsMu.Unlock()
	})

	long := strings.Repeat("A", 1<<20)
	var warned []string
	warn := func(m string) { warned = append(warned, m) }
	warnUnknownModelFor(long, warn)
	warnUnknownModelFor(long, warn)
	warnUnknownModelFor("short-model", warn)

	require.Len(t, warned, 2)
	assert.Equal(t, shortenRefusedText(long), warned[0])
	assert.Equal(t, "short-model", warned[1])
	warnedModelsMu.Lock()
	defer warnedModelsMu.Unlock()
	for k := range warnedModels {
		assert.LessOrEqual(t, len(k), maxRefusedModelChars+len("..."))
	}
}

func TestAudit_LongModelPriceLookupUnshortened(t *testing.T) {
	long := strings.Repeat("m", maxRefusedModelChars+50)
	p, ok := lookupPricing(long, map[string]*ModelPricing{long: {InputPerM: 7}})
	require.True(t, ok)
	assert.InDelta(t, 7, p.InputPerM, 0)
}

func TestAudit_CostBaselineStaysResolveWinner(t *testing.T) {
	cheap := &ModelPricing{InputPerM: 1, OutputPerM: 2}
	dear := &ModelPricing{InputPerM: 100, OutputPerM: 200}
	trip := func(g *Gateway, names ...string) {
		for _, name := range names {
			for i := 0; i < requestBreakerFailureThreshold; i++ {
				g.failoverHealth.record(name, false)
			}
		}
	}
	openDiscovery := func(g *Gateway, name string) {
		st := g.registry.states[name]
		st.mu.Lock()
		st.health = breakerOpen
		st.openUntil = time.Now().Add(time.Hour)
		st.mu.Unlock()
	}
	tests := []struct {
		name    string
		beta    *ModelPricing
		prepare func(g *Gateway)
		want    []string
	}{
		{"open breaker, pricier rest", dear, func(g *Gateway) { trip(g, "alpha") }, []string{"alpha"}},
		{"open breaker, equal rest", cheap, func(g *Gateway) { trip(g, "alpha") }, []string{"beta"}},
		{"all open, pricier rest", dear, func(g *Gateway) { trip(g, "alpha", "beta") }, []string{"alpha"}},
		{"discovery unhealthy, pricier rest", dear, func(g *Gateway) { openDiscovery(g, "alpha") }, []string{"alpha"}},
		{"discovery unhealthy, equal rest", cheap, func(g *Gateway) { openDiscovery(g, "alpha") }, []string{"beta", "alpha"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := testGatewayForCandidates(t, []string{"alpha", "beta"}, failoverConfig{enabled: true, maxAttempts: 3})
			g.cfg = &Config{Pricing: map[string]*ModelPricing{"alpha/shared": cheap, "beta/shared": tc.beta}}
			tc.prepare(g)
			side := func(name string) resolveCandidate {
				return resolveCandidate{providerName: name, canonical: name + "/shared", upstreamModel: "shared"}
			}
			got := g.orderedFailoverCandidates(side("alpha"), []resolveCandidate{side("beta")})
			assert.Equal(t, tc.want, candNames(g.filterCandidatesByCost(got, "shared")))
		})
	}
}
