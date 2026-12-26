package traefikllmgateway

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
)

func relayRequest(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+billingKey)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestAuditAsyncCreateRefusedForLimitedCallers(t *testing.T) {
	t.Parallel()
	var calls atomic.Int64
	srv := billingUpstream(t, &calls)
	limits := map[string]*LimitsConfig{
		"tokens-minute": {TokensPerMinute: 1000000},
		"tokens-day":    {TokensPerDay: 1000000},
		"tokens-month":  {TokensPerMonth: 1000000},
		"cost":          {CostPerDayUSD: 100},
	}
	creates := map[string][]string{
		"openai": {
			"/v1/batches", "/batches", "/v1/batches/", "/v1//batches", "/v1/Batches", "/v1/batches;a=1",
			"/v1/%62atches", "/v1%2Fbatches", "/v1%5Cbatches", "/openai/v1/batches",
		},
		"anthropic": {"/v1/messages/batches"},
		"gemini": {
			"/v1beta/models/m:batchGenerateContent", "/v1beta/models/m%3AbatchGenerateContent",
			"/v1beta/models/m:asyncBatchEmbedContent",
		},
	}
	for name, limit := range limits {
		for ptype, paths := range creates {
			g := billingGateway(t, ptype, srv.URL, &GroupConfig{}, limit)
			for _, path := range paths {
				before := calls.Load()
				w := billingPost(g, "/p"+path, `{"input_file_id":"f"}`)
				assert.Equal(t, http.StatusPaymentRequired, w.Code, "%s %s: %s", name, path, w.Body)
				assert.Contains(t, w.Body.String(), `"invalid_request_error"`, "%s %s", name, path)
				assert.Equal(t, before, calls.Load(), "%s %s reached the upstream", name, path)
			}
		}
	}
}

func TestAuditAsyncCreateAllowedCalls(t *testing.T) {
	t.Parallel()
	var calls atomic.Int64
	srv := billingUpstream(t, &calls)
	limited := billingGateway(t, "openai", srv.URL, &GroupConfig{}, &LimitsConfig{TokensPerDay: 1000000})
	for _, c := range [][2]string{
		{http.MethodGet, "/p/v1/batches"}, {http.MethodGet, "/p/v1/batches/b1"},
		{http.MethodPost, "/p/v1/batches/b1/cancel"}, {http.MethodDelete, "/p/v1/messages/batches/b1"},
	} {
		w := relayRequest(limited, c[0], c[1], "")
		assert.Equal(t, http.StatusOK, w.Code, "%v: %s", c, w.Body)
	}
	unlimited := billingGateway(t, "openai", srv.URL, &GroupConfig{}, &LimitsConfig{RequestsPerMinute: 1000})
	w := relayRequest(unlimited, http.MethodPost, "/p/v1/batches", `{"input_file_id":"f"}`)
	assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
}
