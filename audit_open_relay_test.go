package traefikllmgateway

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

const relaySecret = "org-SECRET-detail" // #nosec G101 -- test marker, not a credential

func relayAuthUpstream(t *testing.T, status int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Www-Authenticate", `Bearer realm="`+relaySecret+`"`)
		w.Header().Set("X-Error-Detail", relaySecret)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
			w.Header().Set("Content-Type", "text/event-stream")
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"error":{"type":"authentication_error","message":"` + relaySecret + `"}}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func relayGateway(t *testing.T, ptype, url string) (*Gateway, *logSink) {
	t.Helper()
	g := billingGateway(t, ptype, url, &GroupConfig{}, nil)
	sink := &logSink{}
	g.requestOut = sink
	return g, sink
}

func assertRelayHidden(t *testing.T, w *httptest.ResponseRecorder, status int) {
	t.Helper()
	assert.Equal(t, status, w.Code, w.Body.String())
	assert.NotContains(t, w.Body.String(), relaySecret)
	assert.Contains(t, w.Body.String(), upstreamAuthRefusal)
	assert.Empty(t, w.Header().Get("Www-Authenticate"))
	assert.Empty(t, w.Header().Get("X-Error-Detail"))
	assert.Equal(t, "application/json", w.Header().Get("Content-Type"))
}

func TestAuditUpstreamAuthErrorsNotRelayed(t *testing.T) {
	t.Parallel()
	chat := `{"model":"p/m1","messages":[{"role":"user","content":"hi"}]}`
	stream := `{"model":"p/m1","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	message := `{"model":"p/m1","max_tokens":5,"messages":[{"role":"user","content":"hi"}]}`
	cases := []struct{ name, ptype, path, body string }{
		{"chat", "openai", "/v1/chat/completions", chat},
		{"chat stream", "openai", "/v1/chat/completions", stream},
		{"chat anthropic", "anthropic", "/v1/chat/completions", stream},
		{"chat gemini", "gemini", "/v1/chat/completions", chat},
		{"embeddings", "openai", "/v1/embeddings", `{"model":"p/m1","input":"x"}`},
		{"messages", "anthropic", "/v1/messages", message},
		{"messages translated", "openai", "/v1/messages", message},
		{"count tokens", "anthropic", "/v1/messages/count_tokens", message},
		{"images", "openai", "/v1/images/generations", `{"model":"p/m1","prompt":"x"}`},
		{"speech", "openai", "/v1/audio/speech", `{"model":"p/m1","input":"x","voice":"a"}`},
		{"passthrough", "openai", "/p/v1/chat/completions", chat},
		{"passthrough stream", "openai", "/p/v1/chat/completions", stream},
		{"passthrough files", "anthropic", "/p/v1/files", ""},
	}
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		srv := relayAuthUpstream(t, status)
		for _, c := range cases {
			t.Run(c.name+" "+http.StatusText(status), func(t *testing.T) {
				g, _ := relayGateway(t, c.ptype, srv.URL)
				assertRelayHidden(t, relayRequest(g, http.MethodPost, c.path, c.body), status)
			})
		}
	}
}

func TestAuditUpstreamAuthErrorIsLoggedAllowlisted(t *testing.T) {
	t.Parallel()
	srv := relayAuthUpstream(t, http.StatusUnauthorized)
	for _, c := range [][2]string{
		{"/p/v1/chat/completions", `{"model":"m1"}`},
		{"/v1/images/generations", `{"model":"p/m1","prompt":"x"}`},
	} {
		g, sink := relayGateway(t, "openai", srv.URL)
		relayRequest(g, http.MethodPost, c[0], c[1])
		lines := sink.lines(t)
		require.Len(t, lines, 1, c[0])
		upstream, ok := lines[0]["upstreamError"].(map[string]any)
		require.True(t, ok, "%s: %v", c[0], lines[0])
		assert.Equal(t, "authentication_error", upstream["type"], c[0])
		assert.Equal(t, 401.0, upstream["status"], c[0])
		assert.NotEqual(t, "denied", lines[0]["outcome"], c[0])
	}
}

func TestAuditOtherUpstreamErrorsStillRelayed(t *testing.T) {
	t.Parallel()
	srv := relayAuthUpstream(t, http.StatusBadRequest)
	g, _ := relayGateway(t, "openai", srv.URL)
	for _, path := range []string{"/v1/chat/completions", "/p/v1/chat/completions"} {
		w := relayRequest(g, http.MethodPost, path, `{"model":"p/m1","messages":[]}`)
		assert.Equal(t, http.StatusBadRequest, w.Code)
		assert.Contains(t, w.Body.String(), relaySecret, path)
	}
}
