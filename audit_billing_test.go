package traefikllmgateway

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	billingKey   = "sk-alice"
	billingModel = "m1"
)

func billingGateway(t *testing.T, ptype, url string, group *GroupConfig, limits *LimitsConfig) *Gateway {
	t.Helper()
	cfg := CreateConfig()
	cfg.Providers = map[string]*ProviderConfig{"p": {Type: ptype, BaseURL: url, APIKey: "k", Models: []string{billingModel}}}
	cfg.Groups = map[string]*GroupConfig{"default": group}
	cfg.Users = &UsersConfig{Inline: []*UserConfig{{Name: "alice", Group: "default", APIKey: billingKey, Limits: limits}}}
	cfg.Pricing = map[string]*ModelPricing{billingModel: {InputPerM: 1, OutputPerM: 1}}
	h, err := New(context.Background(), http.NotFoundHandler(), cfg, "audit")
	require.NoError(t, err)
	return h.(*Gateway)
}

// billingDay sums alice's day counters for one metric.
func billingDay(g *Gateway, metric string) int64 {
	ms := g.limiter.fallback
	ms.mu.Lock()
	defer ms.mu.Unlock()
	var total int64
	for k, e := range ms.data {
		if strings.Contains(k, ":user:alice:"+metric+":day:") {
			total += e.value
		}
	}
	return total
}

func billingPost(g *Gateway, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+billingKey)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	g.ServeHTTP(rec, req)
	return rec
}

func TestAuditPassthroughAnthropicAbortBillsForwardedDeltas(t *testing.T) {
	const deltas, deltaText = 500, 100
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"m1\",\"usage\":{\"input_tokens\":10,\"output_tokens\":1}}}\n\n")
		for i := 0; i < deltas; i++ {
			_, _ = io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\""+strings.Repeat("a", deltaText)+"\"}}\n\n")
		}
		// No message_delta: the stream ends as it does when the client leaves early.
	}))
	defer srv.Close()

	g := billingGateway(t, providerTypeAnthropic, srv.URL, &GroupConfig{}, &LimitsConfig{TokensPerDay: 1 << 30})
	rec := billingPost(g, "/p/v1/messages", `{"model":"m1","stream":true,"messages":[]}`)

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, int64(deltas*deltaText/4), billingDay(g, "tokout"))
	assert.Equal(t, int64(10), billingDay(g, "tokin"))
}

func TestAuditSSEDeltaBytesAcrossWrites(t *testing.T) {
	stream := "data: {\"type\":\"content_block_delta\",\"delta\":{\"text\":\"abcd\"}}\n\n" +
		"data: {\"type\":\"content_block_delta\",\"delta\":{\"thinking\":\"ef\"}}\r\n\r\n" +
		"data: {\"type\":\"content_block_delta\",\"delta\":{\"partial_json\":\"ghi\"}}\r\r" +
		"data: {\"type\":\"message_stop\"}\n"
	b := &sseAccountingBuffer{typeName: providerTypeAnthropic}
	for i := 0; i < len(stream); i++ {
		_, _ = b.Write([]byte{stream[i]})
	}
	assert.Equal(t, int64(9), b.outBytes)
}

func TestAuditVectorRoutesIgnoreStream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"results":[{"index":0,"relevance_score":0.9}],"data":[]}`)
	}))
	defer srv.Close()

	bodies := map[string]string{
		"/v1/rerank":     `{"model":"m1","query":"q","documents":["abcdefgh"],"stream":true}`,
		"/v1/embeddings": `{"model":"m1","input":"abcdefgh","stream":true}`,
	}
	for path, body := range bodies {
		t.Run(path, func(t *testing.T) {
			g := billingGateway(t, providerTypeOpenAI, srv.URL, &GroupConfig{}, &LimitsConfig{TokensPerDay: 1 << 30})
			require.Equal(t, http.StatusOK, billingPost(g, path, body).Code)
			assert.Equal(t, estimatePromptTokens(int64(len(body))), billingDay(g, "tokin"))
		})
	}
}

func TestAuditAmbiguousStreamAndModelKeys(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	}))
	defer srv.Close()
	g := billingGateway(t, providerTypeOpenAI, srv.URL, &GroupConfig{}, nil)

	tests := []struct {
		name, path, extra string
		want              int
	}{
		{"string stream", "/v1/chat/completions", `"stream":"true"`, http.StatusBadRequest},
		{"numeric stream", "/v1/chat/completions", `"stream":1`, http.StatusBadRequest},
		{"capital Stream", "/v1/chat/completions", `"Stream":true`, http.StatusBadRequest},
		{"long s stream", "/v1/chat/completions", `"\u017ftream":true`, http.StatusBadRequest},
		{"capital Model", "/v1/chat/completions", `"Model":"other"`, http.StatusBadRequest},
		{"capital Stream_Options", "/v1/chat/completions", `"Stream_Options":{}`, http.StatusBadRequest},
		{"embeddings Model", "/v1/embeddings", `"Model":"other"`, http.StatusBadRequest},
		{"messages Stream", "/v1/messages", `"Stream":true`, http.StatusBadRequest},
		{"null stream", "/v1/chat/completions", `"stream":null`, http.StatusOK},
		{"bool stream", "/v1/chat/completions", `"stream":false`, http.StatusOK},
		{"messages string stream stays normalised", "/v1/messages", `"stream":"true"`, http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := calls.Load()
			rec := billingPost(g, tt.path, `{"model":"m1","max_tokens":1,"messages":[{"role":"user","content":"hi"}],`+tt.extra+`}`)
			assert.Equal(t, tt.want, rec.Code, rec.Body.String())
			if tt.want != http.StatusOK {
				assert.Equal(t, before, calls.Load(), "upstream must not be called")
			}
		})
	}
}

func TestAuditPassthroughHugeFinalEventIsBilled(t *testing.T) {
	tests := []struct {
		name string
		pad  int
	}{
		{"past the old window", 70 << 10},
		{"past the event bound", maxAccountingTeeBytes + 100},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.ReadAll(r.Body)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"model\":\"m1\",\"usage\":null}}\n\n")
				_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"model\":\"m1\",\"instructions\":\""+strings.Repeat("a", tt.pad)+"\",\"usage\":{\"input_tokens\":17000,\"output_tokens\":100000},\"metadata\":{}}}\n\n")
			}))
			defer srv.Close()
			g := billingGateway(t, providerTypeOpenAI, srv.URL, &GroupConfig{}, nil)

			require.Equal(t, http.StatusOK, billingPost(g, "/p/v1/responses", `{"model":"m1","stream":true,"input":"x"}`).Code)

			assert.Equal(t, int64(17000), billingDay(g, "tokin"))
			assert.Equal(t, int64(100000), billingDay(g, "tokout"))
			assert.Zero(t, atomic.LoadInt64(&g.teeBudget.used), "tee budget must be returned")
		})
	}
}

func billingUpstream(t *testing.T, calls *atomic.Int64) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"model":"m1","choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestAuditModelSelectorFields(t *testing.T) {
	var calls atomic.Int64
	srv := billingUpstream(t, &calls)
	restricted := &GroupConfig{Models: []string{billingModel, "p/" + billingModel}}
	budget := &LimitsConfig{CostPerDayUSD: 100}
	callers := []struct {
		group  *GroupConfig
		limits *LimitsConfig
		name   string
		want   int
	}{
		{restricted, nil, "model restriction", http.StatusBadRequest},
		{&GroupConfig{}, budget, "cost budget", http.StatusBadRequest},
		{&GroupConfig{}, nil, "unrestricted", http.StatusOK},
	}
	paths := []string{"/v1/chat/completions", "/v1/messages", "/p/v1/chat/completions"}
	fields := []string{`"models":["big"]`, `"fallbacks":[{"model":"big"}]`, `"Fallbacks":["big"]`, `"model\u017f":["big"]`}
	for _, c := range callers {
		for _, path := range paths {
			for _, field := range fields {
				t.Run(c.name+path+field, func(t *testing.T) {
					g := billingGateway(t, providerTypeOpenAI, srv.URL, c.group, c.limits)
					before := calls.Load()
					rec := billingPost(g, path, `{"model":"m1","max_tokens":1,"messages":[{"role":"user","content":"hi"}],`+field+`}`)
					if c.want == http.StatusOK {
						// The translated messages reply of this fake is not the point here.
						assert.Equal(t, before+1, calls.Load(), rec.Body.String())
						return
					}
					assert.Equal(t, c.want, rec.Code, rec.Body.String())
					assert.Equal(t, before, calls.Load(), "upstream must not be called")
				})
			}
		}
	}
	t.Run("null selector is allowed", func(t *testing.T) {
		g := billingGateway(t, providerTypeOpenAI, srv.URL, restricted, budget)
		for _, path := range paths {
			rec := billingPost(g, path, `{"model":"m1","messages":[{"role":"user","content":"hi"}],"models":null}`)
			assert.Equal(t, http.StatusOK, rec.Code, path+rec.Body.String())
		}
	})
	t.Run("past the first peek window", func(t *testing.T) {
		g := billingGateway(t, providerTypeOpenAI, srv.URL, &GroupConfig{}, budget)
		before := calls.Load()
		rec := billingPost(g, "/p/v1/chat/completions", `{"model":"m1","x":"`+strings.Repeat("a", maxModelPeekBytes)+`","models":["big"]}`)
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Equal(t, before, calls.Load())
	})
}

func TestAuditBackgroundResponses(t *testing.T) {
	var calls atomic.Int64
	srv := billingUpstream(t, &calls)
	tests := []struct {
		limits            *LimitsConfig
		name, path, field string
		want              int
	}{
		{&LimitsConfig{TokensPerDay: 1000}, "token limit", "/p/v1/responses", `"background":true`, http.StatusBadRequest},
		{&LimitsConfig{CostPerMonthUSD: 10}, "cost limit", "/p/v1/responses/", `"background":true`, http.StatusBadRequest},
		{&LimitsConfig{TokensPerMinute: 1000}, "case and string", "/p/v1/respon%73es", `"BackGround":"true"`, http.StatusBadRequest},
		{&LimitsConfig{TokensPerDay: 1000}, "false", "/p/v1/responses", `"background":false`, http.StatusOK},
		{nil, "no limit", "/p/v1/responses", `"background":true`, http.StatusOK},
		{&LimitsConfig{RequestsPerDay: 10}, "request limit only", "/p/v1/responses", `"background":true`, http.StatusOK},
		{&LimitsConfig{TokensPerDay: 1000}, "other path", "/p/v1/images/generations", `"background":"transparent"`, http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := billingGateway(t, providerTypeOpenAI, srv.URL, &GroupConfig{}, tt.limits)
			before := calls.Load()
			rec := billingPost(g, tt.path, `{"model":"m1","input":"x",`+tt.field+`}`)
			assert.Equal(t, tt.want, rec.Code, rec.Body.String())
			if tt.want != http.StatusOK {
				assert.Equal(t, before, calls.Load(), "upstream must not be called")
			}
		})
	}
}

func TestAuditProxyStripsRewriteHeaders(t *testing.T) {
	var seen http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Clone()
	}))
	defer srv.Close()
	g := billingGateway(t, providerTypeOpenAI, srv.URL, &GroupConfig{}, nil)
	req := httptest.NewRequest(http.MethodGet, "/p/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+billingKey)
	stripped := []string{"X-HTTP-Method-Override", "X-Original-URL", "X-Rewrite-URL"}
	for _, name := range stripped {
		req.Header.Set(name, "x")
	}

	g.ServeHTTP(httptest.NewRecorder(), req)

	require.NotNil(t, seen)
	for _, name := range stripped {
		assert.Empty(t, seen.Get(name), name)
	}
}

// billingAbandon sends body and leaves once the upstream has read it.
func billingAbandon(t *testing.T, ptype, path, body string) *Gateway {
	t.Helper()
	got := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		close(got)
		<-release
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	g := billingGateway(t, ptype, srv.URL, &GroupConfig{}, &LimitsConfig{TokensPerDay: 1 << 30})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-got
		cancel()
	}()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer "+billingKey)
	req.Header.Set("Content-Type", "application/json")
	g.ServeHTTP(httptest.NewRecorder(), req)
	return g
}

func TestAuditAbandonedRequestBillsThePrompt(t *testing.T) {
	const body = `{"model":"m1","max_tokens":10,"messages":[{"role":"user","content":"hello there"}]}`
	const streamed = `{"model":"m1","stream":true,"max_tokens":10,"messages":[{"role":"user","content":"hello there"}]}`
	tests := []struct {
		ptype, path, body string
	}{
		{providerTypeOpenAI, "/v1/chat/completions", body},
		{providerTypeOpenAI, "/v1/chat/completions", streamed},
		{providerTypeAnthropic, "/v1/chat/completions", body},
		{providerTypeGemini, "/v1/chat/completions", body},
		{providerTypeAnthropic, "/v1/messages", body},
		{providerTypeOpenAI, "/v1/messages", streamed},
		{providerTypeOpenAI, "/v1/embeddings", `{"model":"m1","input":"hello there"}`},
		{providerTypeOpenAI, "/p/v1/chat/completions", body},
		{providerTypeAnthropic, "/p/v1/messages", streamed},
		{providerTypeOpenAI, "/p/v1/embeddings/", `{"model":"m1","input":"hello there"}`},
		{providerTypeOpenAI, "/p/v1/embeddings;x", `{"model":"m1","input":"hello there"}`},
	}
	for _, tt := range tests {
		t.Run(tt.ptype+tt.path+tt.body, func(t *testing.T) {
			g := billingAbandon(t, tt.ptype, tt.path, tt.body)
			assert.Equal(t, estimatePromptTokens(int64(len(tt.body))), billingDay(g, "tokin"))
			assert.Zero(t, billingDay(g, "tokout"))
		})
	}
	t.Run("a path that runs no model is free", func(t *testing.T) {
		g := billingAbandon(t, providerTypeOpenAI, "/p/v1/moderations", body)
		assert.Zero(t, billingDay(g, "tokin"))
	})
}

func TestAuditNothingBilledWhenNotSent(t *testing.T) {
	var calls atomic.Int64
	srv := billingUpstream(t, &calls)
	for _, path := range []string{"/v1/chat/completions", "/p/v1/chat/completions"} {
		t.Run(path, func(t *testing.T) {
			g := billingGateway(t, providerTypeOpenAI, srv.URL, &GroupConfig{}, &LimitsConfig{TokensPerDay: 1 << 30})
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"model":"m1","messages":[]}`)).WithContext(ctx)
			req.Header.Set("Authorization", "Bearer "+billingKey)

			g.ServeHTTP(httptest.NewRecorder(), req)

			assert.Zero(t, billingDay(g, "tokin"))
		})
	}
}

func TestAuditRejectedAttemptIsNotOwed(t *testing.T) {
	ctx, sent := trackSent(context.Background())
	sent.state = 1
	attemptRecorderFromContext(ctx)(&http.Response{StatusCode: http.StatusInternalServerError}, nil)
	assert.False(t, sent.owed())
}
