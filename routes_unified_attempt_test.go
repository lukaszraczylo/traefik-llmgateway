package traefikllmgateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// bodyRecorder is an upstream that records every request body it receives.
type bodyRecorder struct {
	bodies []string
	mu     sync.Mutex
}

func (b *bodyRecorder) add(s string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.bodies = append(b.bodies, s)
}

func (b *bodyRecorder) all() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.bodies...)
}

func recordingServer(status int, body string, rec *bodyRecorder) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		rec.add(string(raw))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
}

func newCachedFailoverGateway(t *testing.T, alpha, beta *httptest.Server) (http.Handler, *Gateway) {
	t.Helper()
	redisLn := newBehavioralRedisServer(t)
	cfg := twoProviderFailoverConfig(alpha, beta)
	cfg.ModelAliases = map[string]string{"fast": "shared"}
	cfg.Redis = &RedisConfig{Address: redisLn.Addr().String()}
	cfg.Cache = CacheConfig{Enabled: true, TTL: "1m", MaxBodyBytes: 1 << 20}
	h, err := New(context.Background(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), cfg, "llmgw")
	require.NoError(t, err)
	gw, ok := h.(*Gateway)
	require.True(t, ok)
	return h, gw
}

// Golden values were captured from the pre-refactor implementation, where
// the model was rewritten once on pristineReq. The per-attempt rewrite must
// produce the same bytes.
const (
	goldenKeyNormal   = "llmgw:cache:77de5fc75c72e1181bf99a80040173eb30519d80e71b5ba6008ad4a3821128a3"
	goldenKeyFailover = "llmgw:cache:57d6f218ff1c7343e0b6af6d061c0256e9130c9b86eb79de224d0b736a2bbac9"
	goldenKeyAlias    = "llmgw:cache:a0e6793644ed6a16c2d46ce15f03b82b4d87d1cca3ef4a8756ed2857c86a9c70"
)

func TestCacheKeyPinned_NormalFailoverAndAlias(t *testing.T) {
	tests := []struct {
		name         string
		model        string
		wantProvider string
		golden       string
		alphaStatus  int
	}{
		{name: "normal", model: "shared", alphaStatus: http.StatusOK, wantProvider: "alpha", golden: goldenKeyNormal},
		{name: "failover_beta_wins", model: "shared", alphaStatus: http.StatusInternalServerError, wantProvider: "beta", golden: goldenKeyFailover},
		{name: "alias_failover", model: "fast", alphaStatus: http.StatusInternalServerError, wantProvider: "beta", golden: goldenKeyAlias},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var aRec, bRec bodyRecorder
			alpha := recordingServer(tt.alphaStatus, successRespBody, &aRec)
			defer alpha.Close()
			beta := recordingServer(http.StatusOK, successRespBody, &bRec)
			defer beta.Close()
			h, gw := newCachedFailoverGateway(t, alpha, beta)

			msgs := []any{map[string]any{"role": "user", "content": "hi"}}
			req := newUnifiedRequest(t, http.MethodPost, "/v1/chat/completions", "sk-alice", map[string]any{"model": tt.model, "messages": msgs})
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Equal(t, "miss", rec.Header().Get("X-Llmgw-Cache"))

			want := cacheKey(tt.wantProvider, "shared", tt.model, cacheEndpointChat, map[string]any{"model": "shared", "messages": msgs})
			assert.Equal(t, tt.golden, want, "key must stay byte-identical to the pre-refactor value")
			_, hit := gw.cache.lookup(want)
			assert.True(t, hit, "response must be stored under the pinned key")
		})
	}
}

func TestFailover_NoStreamOptionsOrAliasKeyLeakToUpstream(t *testing.T) {
	for _, stream := range []bool{false, true} {
		name := "non_stream"
		if stream {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			var aRec, bRec bodyRecorder
			alpha := recordingServer(http.StatusInternalServerError, `{"error":{"message":"down","type":"server_error"}}`, &aRec)
			defer alpha.Close()
			beta := recordingServer(http.StatusOK, successRespBody, &bRec)
			defer beta.Close()

			cfg := twoProviderFailoverConfig(alpha, beta)
			h, err := New(context.Background(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), cfg, "llmgw")
			require.NoError(t, err)

			body := map[string]any{"model": "shared", "messages": []any{map[string]any{"role": "user", "content": "hi"}}}
			if stream {
				body["stream"] = true
			}
			req := newUnifiedRequest(t, http.MethodPost, "/v1/chat/completions", "sk-alice", body)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

			aBodies, bBodies := aRec.all(), bRec.all()
			require.Len(t, aBodies, 1)
			require.Len(t, bBodies, 1)
			for _, b := range append(aBodies, bBodies...) {
				assert.NotContains(t, b, gatewayAliasKey)
				assert.Contains(t, b, `"model":"shared"`)
			}
			assert.JSONEq(t, aBodies[0], bBodies[0], "failover attempt must send the same upstream body as the first attempt")
			if !stream {
				assert.NotContains(t, bBodies[0], "stream_options", "a non-streaming client never gets stream_options injected")
			}
		})
	}
}

func TestFailover_SameModelServedByBothProviders(t *testing.T) {
	var aRec, bRec bodyRecorder
	alpha := recordingServer(http.StatusServiceUnavailable, `{"error":{"message":"down","type":"server_error"}}`, &aRec)
	defer alpha.Close()
	beta := recordingServer(http.StatusOK, successRespBody, &bRec)
	defer beta.Close()

	cfg := twoProviderFailoverConfig(alpha, beta)
	h, err := New(context.Background(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), cfg, "llmgw")
	require.NoError(t, err)

	req := newUnifiedRequest(t, http.MethodPost, "/v1/chat/completions", "sk-alice", map[string]any{"model": "shared", "messages": []any{map[string]any{"role": "user", "content": "hi"}}})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, successRespBody, rec.Body.String())
	assert.Len(t, aRec.all(), 1)
	assert.Len(t, bRec.all(), 1)
}

func estimateLogFor(t *testing.T, providerType, model string, frames []string) string {
	t.Helper()
	srv := hangupServer(t, "text/event-stream", frames)
	defer srv.Close()
	gw := newStreamBillingGateway(t, providerType, srv.URL, model)
	body := map[string]any{"model": model, "stream": true, "max_tokens": 100, "messages": []any{map[string]any{"role": "user", "content": "hi"}}}
	return captureStderr(t, func() {
		gw.ServeHTTP(newRecordingWriter(), newUnifiedRequest(t, http.MethodPost, "/v1/chat/completions", "sk-alice", body))
	})
}

func TestEstimatedUsageLog_NamesWhatWasEstimated(t *testing.T) {
	t.Run("completion only", func(t *testing.T) {
		out := estimateLogFor(t, providerTypeAnthropic, "claude-test", anthropicFrames(20, false))
		if !strings.Contains(out, "logged as estimated (completion tokens derived from streamed output size") {
			t.Errorf("log = %q, want completion-only estimate", out)
		}
		if strings.Contains(out, "prompt tokens derived from request body size") {
			t.Errorf("log claims the prompt was estimated: %q", out)
		}
	})
	t.Run("prompt and completion", func(t *testing.T) {
		out := estimateLogFor(t, providerTypeOpenAI, "gpt-test", openAIContentFrames(12))
		if !strings.Contains(out, "prompt tokens derived from request body size, completion tokens from streamed output size") {
			t.Errorf("log = %q, want prompt and completion estimate", out)
		}
	})
}

func TestEstimatedUsageLog_GeminiEmbeddingsNamesInputEstimate(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"embedding":{"values":[0.1,0.2]}}`))
	}))
	defer srv.Close()
	gw := newStreamBillingGateway(t, providerTypeGemini, srv.URL, "text-embedding-004")
	body := map[string]any{"model": "text-embedding-004", "input": "hello world"}
	out := captureStderr(t, func() {
		gw.ServeHTTP(httptest.NewRecorder(), newUnifiedRequest(t, http.MethodPost, "/v1/embeddings", "sk-alice", body))
	})
	if !strings.Contains(out, "logged as estimated (prompt tokens estimated by the adapter from the input text size") {
		t.Errorf("log = %q, want the adapter input estimate message", out)
	}
	if strings.Contains(out, "derived from sizes") {
		t.Errorf("log fell through to the vague default: %q", out)
	}
}

// TestHandleModels_ContextWindowAndPricing_FieldPresenceOmission is the
// HTTP-level counterpart to registry_modelmeta_test.go's listFor
// coverage: a real GET /v1/models request through the full Gateway,
// proving the OpenAI-compat-safe extension fields (feature v0.23:
// "context_window", "pricing") are present with the expected values for
// a model with known metadata, present-with-zeros for an explicitly free
// one, and entirely absent (not present as null or 0) for a model
// nothing knows anything about.
func TestHandleModels_ContextWindowAndPricing_FieldPresenceOmission(t *testing.T) {
	t.Parallel()
	cfg := CreateConfig()
	cfg.Providers = map[string]*ProviderConfig{
		"openai": {Type: "openai", APIKey: "sk-test", Models: []string{"gpt-test", "free-model", "unknown-model"}},
	}
	cfg.Groups = map[string]*GroupConfig{"default": {}}
	cfg.Users = &UsersConfig{Inline: []*UserConfig{{Name: "tester", Group: "default", APIKey: "sk-user"}}}
	cfg.ModelMeta = map[string]*ModelMetaConfig{
		"gpt-test":   {ContextTokens: 128000, InputCostPerMTokMicroUSD: 1_250_000, OutputCostPerMTokMicroUSD: 10_000_000},
		"free-model": {ContextTokens: 32768, Free: true},
	}

	h, err := New(context.Background(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), cfg, "llmgw")
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer sk-user")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}

	var body struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}

	byID := make(map[string]map[string]any, len(body.Data))
	for _, entry := range body.Data {
		id, _ := entry["id"].(string)
		byID[id] = entry
	}

	priced, ok := byID["gpt-test"]
	if !ok {
		t.Fatalf("response missing gpt-test: %v", body.Data)
	}
	if priced["context_window"] != 128000.0 {
		t.Errorf(`gpt-test["context_window"] = %v, want 128000`, priced["context_window"])
	}
	pricing, ok := priced["pricing"].(map[string]any)
	if !ok || pricing["input_per_mtok_usd"] != 1.25 || pricing["output_per_mtok_usd"] != 10.0 {
		t.Errorf(`gpt-test["pricing"] = %v, want {input_per_mtok_usd:1.25 output_per_mtok_usd:10}`, priced["pricing"])
	}

	free, ok := byID["free-model"]
	if !ok {
		t.Fatalf("response missing free-model: %v", body.Data)
	}
	freePricing, ok := free["pricing"].(map[string]any)
	if !ok {
		t.Fatalf(`free-model["pricing"] missing, want present with zeros (explicit free, not absent)`)
	}
	if freePricing["input_per_mtok_usd"] != 0.0 || freePricing["output_per_mtok_usd"] != 0.0 {
		t.Errorf(`free-model["pricing"] = %v, want zeros`, freePricing)
	}

	unknown, ok := byID["unknown-model"]
	if !ok {
		t.Fatalf("response missing unknown-model: %v", body.Data)
	}
	if _, present := unknown["context_window"]; present {
		t.Errorf(`unknown-model["context_window"] present (%v), want entirely omitted`, unknown["context_window"])
	}
	if _, present := unknown["pricing"]; present {
		t.Errorf(`unknown-model["pricing"] present (%v), want entirely omitted`, unknown["pricing"])
	}
}
