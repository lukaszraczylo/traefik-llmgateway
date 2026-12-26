package traefikllmgateway

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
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
	stream := "data: {\"type\":\"content_block_delta\",\"delta\":{\"text\":\"abcd\"}}\n" +
		"data: {\"type\":\"content_block_delta\",\"delta\":{\"thinking\":\"ef\"}}\r\n" +
		"data: {\"type\":\"content_block_delta\",\"delta\":{\"partial_json\":\"ghi\"}}\n" +
		"data: {\"type\":\"message_stop\"}\n"
	b := &sseAccountingBuffer{}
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
