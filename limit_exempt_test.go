package traefikllmgateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func exemptGateway(t *testing.T, exempt []string, limits *LimitsConfig, kinds map[string]string) (http.Handler, *Gateway) {
	t.Helper()
	groups := map[string]*GroupConfig{"friends": {}}
	users := []*UserConfig{{Name: "a", Group: "friends", APIKey: "sk-a", Limits: limits}}
	return memberLimitsGateway(t, groups, users, withRateLimitHeaders, func(c *Config) {
		c.LimitExemptKinds = exempt
		c.Providers["openai"].Kinds = kinds
	})
}

func exemptPost(h http.Handler, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer sk-a")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

const embedBody = `{"model":"gpt-test","input":"hi"}`

func TestLimitExempt_EmbeddingsNeverLimitedWhileChatIs(t *testing.T) {
	h, gw := exemptGateway(t, []string{"embedding"}, &LimitsConfig{
		RequestsPerMinute: 2, TokensPerMinute: 100, RequestsPerDay: 3,
		Pacing: &PacingConfig{StartPct: 1, MaxDelay: "2s"},
	}, nil)
	start := time.Now()
	for i := 0; i < 6; i++ {
		rec := exemptPost(h, "/v1/embeddings", embedBody)
		require.Equal(t, http.StatusOK, rec.Code, "embedding %d: %s", i+1, rec.Body.String())
		assert.Empty(t, rec.Header().Get(pacedHeader), "embedding %d is never paced", i+1)
		for k := range rec.Header() {
			assert.False(t, isRateLimitHeader(k), "exempt responses carry no rate-limit header, got %s", k)
		}
	}
	assert.Less(t, time.Since(start), time.Second)

	x, _ := gw.limiter.getCounter("user", "a", metricExempt, windowMonth, gw.limiter.now())
	assert.EqualValues(t, 6, x, "exempt requests are still counted, in the exempt counter")
	tok, _ := gw.limiter.getCounter(kindModel, "openai/gpt-test", metricTokIn, windowDay, gw.limiter.now())
	assert.EqualValues(t, 6*30, tok, "exempt usage is still in per-model usage")

	assert.Equal(t, http.StatusOK, memberLimitsChat(t, h, "sk-a").Code)
	assert.Equal(t, http.StatusOK, memberLimitsChat(t, h, "sk-a").Code)
	rec := memberLimitsChat(t, h, "sk-a")
	assert.Equal(t, http.StatusTooManyRequests, rec.Code, "chat is still limited, by its own requests only")
	assert.NotEmpty(t, rec.Header().Get("x-ratelimit-limit-requests"))
}

func TestLimitExempt_UnsetKeepsEmbeddingsLimited(t *testing.T) {
	h, _ := exemptGateway(t, nil, &LimitsConfig{RequestsPerMinute: 2}, nil)
	assert.Equal(t, http.StatusOK, exemptPost(h, "/v1/embeddings", embedBody).Code)
	rec := exemptPost(h, "/v1/embeddings", embedBody)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "0", rec.Header().Get("x-ratelimit-remaining-requests"))
	assert.Equal(t, http.StatusTooManyRequests, exemptPost(h, "/v1/embeddings", embedBody).Code)
}

func TestLimitExempt_OtherKindStaysLimited(t *testing.T) {
	h, _ := exemptGateway(t, []string{"reranking"}, &LimitsConfig{RequestsPerMinute: 1}, nil)
	assert.Equal(t, http.StatusOK, exemptPost(h, "/v1/embeddings", embedBody).Code)
	assert.Equal(t, http.StatusTooManyRequests, exemptPost(h, "/v1/embeddings", embedBody).Code, "embedding is not in the exempt list")
}

func TestLimitExempt_RerankPassthroughPath(t *testing.T) {
	for name, kinds := range map[string]map[string]string{
		"configured path kind": {"/v1/score": "reranking"},
		"built-in rerank path": nil,
	} {
		t.Run(name, func(t *testing.T) {
			path := "/openai/v1/rerank"
			if kinds != nil {
				path = "/openai/v1/score"
			}
			h, gw := exemptGateway(t, []string{"reranking"}, &LimitsConfig{RequestsPerMinute: 1}, kinds)
			for i := 0; i < 4; i++ {
				rec := exemptPost(h, path, `{"query":"q","documents":["a"]}`)
				require.Equal(t, http.StatusOK, rec.Code, "rerank %d: %s", i+1, rec.Body.String())
			}
			n, _ := gw.limiter.getCounter("user", "a", metricExempt, windowMonth, gw.limiter.now())
			assert.EqualValues(t, 4, n, "still counted, in the exempt counter")
		})
	}
}

func TestLimitExempt_RerankPassthroughByModelKind(t *testing.T) {
	h, _ := exemptGateway(t, []string{"reranking"}, &LimitsConfig{RequestsPerMinute: 1},
		map[string]string{"bge-reranker": "reranking"})
	for i := 0; i < 4; i++ {
		rec := exemptPost(h, "/openai/v1/score", `{"model":"bge-reranker","query":"q"}`)
		require.Equal(t, http.StatusOK, rec.Code, "scored %d: %s", i+1, rec.Body.String())
	}
}

func TestLimitExempt_UnlistedModelKindStaysLimited(t *testing.T) {
	h, _ := exemptGateway(t, []string{"reranking"}, &LimitsConfig{RequestsPerMinute: 1},
		map[string]string{"bge-reranker": "reranking"})
	assert.Equal(t, http.StatusOK, exemptPost(h, "/openai/v1/score", `{"model":"gpt-test"}`).Code)
	assert.Equal(t, http.StatusTooManyRequests, exemptPost(h, "/openai/v1/score", `{"model":"gpt-test"}`).Code)
}

func TestLimitExempt_TokenBudgetsNeverBlockExemptRequests(t *testing.T) {
	h, _ := exemptGateway(t, []string{"embedding"}, &LimitsConfig{TokensPerMinute: 10, TokensPerDay: 10, CostPerDayUSD: 0.000001}, nil)
	for i := 0; i < 4; i++ {
		require.Equal(t, http.StatusOK, exemptPost(h, "/v1/embeddings", embedBody).Code, "embedding %d", i+1)
	}
}

func TestLimitExempt_UnsetPassthroughDoesNotPeekBody(t *testing.T) {
	h, _ := exemptGateway(t, nil, &LimitsConfig{RequestsPerMinute: 1}, map[string]string{"/v1/rerank": "reranking"})
	assert.Equal(t, http.StatusOK, exemptPost(h, "/openai/v1/rerank", `{"q":1}`).Code)
	assert.Equal(t, http.StatusTooManyRequests, exemptPost(h, "/openai/v1/rerank", `{"q":1}`).Code)
}

func TestLimitExempt_RejectsBlankKind(t *testing.T) {
	cfg := CreateConfig()
	cfg.Providers = map[string]*ProviderConfig{"openai": {Type: providerTypeOpenAI, BaseURL: "http://127.0.0.1:1", APIKey: "k"}}
	cfg.LimitExemptKinds = []string{"embedding", " "}
	_, err := newGateway(context.Background(), nil, cfg, "x")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "limitExemptKinds")
}

func TestLimitExempt_ManyEmbeddingsLeaveChatLimitsUntouched(t *testing.T) {
	h, gw := exemptGateway(t, []string{"embedding"}, &LimitsConfig{RequestsPerMinute: 5, RequestsPerDay: 10, TokensPerMinute: 100, TokensPerDay: 100}, nil)
	for i := 0; i < 1000; i++ {
		require.Equal(t, http.StatusOK, exemptPost(h, "/v1/embeddings", embedBody).Code, "embedding %d", i+1)
	}
	rec := memberLimitsChat(t, h, "sk-a")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "4", rec.Header().Get("x-ratelimit-remaining-requests"), "RPM untouched by embeddings")
	assert.Equal(t, "100", rec.Header().Get("x-ratelimit-limit-tokens"))
	remaining, err := strconv.Atoi(rec.Header().Get("x-ratelimit-remaining-tokens"))
	require.NoError(t, err)
	assert.Greater(t, remaining, 50, "TPM holds only the chat request's own pre-charge, not 1000 embeddings")
	day, _ := gw.limiter.getCounter("user", "a", metricReq, windowDay, gw.limiter.now())
	assert.EqualValues(t, 1, day, "RPD counts the chat request only")
}

func TestLimitExempt_NoLimitWindowCounterMoves(t *testing.T) {
	h, gw := exemptGateway(t, []string{"embedding"}, &LimitsConfig{RequestsPerMinute: 5, TokensPerMinute: 100}, nil)
	now := gw.limiter.now()
	for i := 0; i < 3; i++ {
		require.Equal(t, http.StatusOK, exemptPost(h, "/v1/embeddings", embedBody).Code)
	}
	for _, sc := range []struct{ kind, id string }{{"user", "a"}, {"group", "friends"}, {totalScopeKind, totalScopeID}} {
		for _, m := range []string{metricReq, metricTokIn, metricTokOut, metricCost} {
			for _, w := range []string{windowMin, windowHour, windowDay, windowMonth} {
				v, _ := gw.limiter.getCounter(sc.kind, sc.id, m, w, now)
				assert.EqualValues(t, 0, v, "%s/%s %s %s", sc.kind, sc.id, m, w)
			}
		}
	}
}

func TestLimitExempt_PerModelUsageAndExemptCounterStillRecorded(t *testing.T) {
	h, gw := exemptGateway(t, []string{"embedding"}, &LimitsConfig{RequestsPerMinute: 1}, nil)
	for i := 0; i < 4; i++ {
		require.Equal(t, http.StatusOK, exemptPost(h, "/v1/embeddings", embedBody).Code)
	}
	now := gw.limiter.now()
	reqs, _ := gw.limiter.getCounter(kindModel, "openai/gpt-test", metricReq, windowDay, now)
	assert.EqualValues(t, 4, reqs, "per-model usage still counts exempt requests")
	tok, _ := gw.limiter.getCounter(kindModel, "openai/gpt-test", metricTokIn, windowDay, now)
	assert.EqualValues(t, 4*30, tok)

	x, _ := gw.limiter.getCounter("user", "a", metricExempt, windowMonth, now)
	assert.EqualValues(t, 4, x, "exempt counter")
	got := gw.buildAdminUsage()
	assert.EqualValues(t, 4, findUsageEntry(t, got.Users, "a").ExemptRequestsPerMonth)
	assert.EqualValues(t, 0, findUsageEntry(t, got.Users, "a").RequestsPerDay)
}
