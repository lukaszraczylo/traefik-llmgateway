package traefikllmgateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPassthroughBase_Resolution(t *testing.T) {
	a := newOpenAIAdapter("gx10", "http://base", "")
	a.modelBases = map[string]string{"m1": "http://m1"}
	a.pathBases = map[string]string{
		"/v1/decide":       "http://decide",
		"/v1/decide/batch": "http://batch",
	}
	tests := []struct {
		name, model, path, want string
	}{
		{"model hit bare", "m1", "/v1/rerank", "http://m1"},
		{"model hit prefixed", "gx10/m1", "/v1/rerank", "http://m1"},
		{"model beats path", "m1", "/v1/decide", "http://m1"},
		{"model miss falls to base", "other", "/v1/rerank", "http://base"},
		{"other provider prefix is not stripped", "x/m1", "/v1/rerank", "http://base"},
		{"path exact", "", "/v1/decide", "http://decide"},
		{"path longest prefix wins", "", "/v1/decide/batch", "http://batch"},
		{"path sub-segment uses shorter prefix", "", "/v1/decide/other", "http://decide"},
		{"path segment boundary respected", "", "/v1/decider", "http://base"},
		{"path miss", "", "/v1/chat/completions", "http://base"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, a.passthroughBase(tc.model, tc.path))
		})
	}
}

func TestBaseForCtx(t *testing.T) {
	a := newOpenAIAdapter("gx10", "http://base", "")
	assert.Equal(t, "http://base", a.baseForCtx(withUpstreamModel(context.Background(), "m1")))
	a.modelBases = map[string]string{"m1": "http://m1"}
	assert.Equal(t, "http://m1", a.baseForCtx(withUpstreamModel(context.Background(), "m1")))
	assert.Equal(t, "http://base", a.baseForCtx(withUpstreamModel(context.Background(), "m2")))
	assert.Equal(t, "http://base", a.baseForCtx(context.Background()))
}

func TestBuildAdapters_UpstreamURLValidation(t *testing.T) {
	tests := []struct {
		name    string
		wantErr string
		pc      ProviderConfig
	}{
		{"valid", "", ProviderConfig{Type: "openai", ModelBaseURLs: map[string]string{"m": "http://h:8000/"}, PathBaseURLs: map[string]string{"/v1/decide": "https://h"}}},
		{"malformed model url", "modelBaseUrls", ProviderConfig{Type: "openai", ModelBaseURLs: map[string]string{"m": "http://[::1"}}},
		{"no scheme", "absolute http(s) URL", ProviderConfig{Type: "openai", ModelBaseURLs: map[string]string{"m": "host:8000"}}},
		{"bad scheme", "absolute http(s) URL", ProviderConfig{Type: "openai", ModelBaseURLs: map[string]string{"m": "ftp://h"}}},
		{"userinfo", "userinfo", ProviderConfig{Type: "openai", ModelBaseURLs: map[string]string{"m": "http://u:p@h"}}}, //nolint:gosec // deliberately credential-bearing input
		{"query", "userinfo, query or fragment", ProviderConfig{Type: "openai", PathBaseURLs: map[string]string{"/p": "http://h?x=1"}}},
		{"empty model key", "empty key", ProviderConfig{Type: "openai", ModelBaseURLs: map[string]string{"": "http://h"}}},
		{"path key without slash", "must start with", ProviderConfig{Type: "openai", PathBaseURLs: map[string]string{"v1/decide": "http://h"}}},
		{"bad path url", "pathBaseUrls", ProviderConfig{Type: "openai", PathBaseURLs: map[string]string{"/p": "::"}}},
		{"non-openai type", "type \"openai\" only", ProviderConfig{Type: "anthropic", APIKey: "k", ModelBaseURLs: map[string]string{"m": "http://h"}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pc := tc.pc
			adapters, err := buildAdapters(&Config{Providers: map[string]*ProviderConfig{"p": &pc}})
			if tc.wantErr == "" {
				require.NoError(t, err)
				oa, ok := adapters["p"].(*openaiAdapter)
				require.True(t, ok)
				assert.Equal(t, "http://h:8000", oa.modelBases["m"])
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
			assert.NotContains(t, err.Error(), "u:p@", "error must not echo the URL")
		})
	}
}

func TestBuildAdapters_NoUpstreamFields_Unchanged(t *testing.T) {
	adapters, err := buildAdapters(&Config{Providers: map[string]*ProviderConfig{
		"p": {Type: "openai", BaseURL: "http://base/"},
	}})
	require.NoError(t, err)
	oa, ok := adapters["p"].(*openaiAdapter)
	require.True(t, ok)
	assert.Nil(t, oa.modelBases)
	assert.Nil(t, oa.pathBases)
	assert.False(t, oa.hasUpstreamOverrides())
	assert.Equal(t, "http://base", oa.baseForCtx(withUpstreamModel(context.Background(), "any")))
	assert.Equal(t, "http://base", oa.passthroughBase("any", "/v1/decide"))
}

type upstreamHit struct{ server, path, auth, model string }

type upstreamRecorder struct {
	hits []upstreamHit
	mu   sync.Mutex
}

func (u *upstreamRecorder) handler(server, respContentType, respBody string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		model := ""
		if i := strings.Index(string(b), `"model":"`); i >= 0 {
			rest := string(b)[i+len(`"model":"`):]
			model = rest[:strings.Index(rest, `"`)]
		}
		u.mu.Lock()
		u.hits = append(u.hits, upstreamHit{server, r.URL.Path, r.Header.Get("Authorization"), model})
		u.mu.Unlock()
		w.Header().Set("Content-Type", respContentType)
		_, _ = w.Write([]byte(respBody))
	}
}

func (u *upstreamRecorder) snapshot() []upstreamHit {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]upstreamHit(nil), u.hits...)
}

func newUpstreamsGateway(t *testing.T, pc *ProviderConfig) http.Handler {
	t.Helper()
	cfg := CreateConfig()
	cfg.Providers = map[string]*ProviderConfig{"gx10": pc}
	cfg.Groups = map[string]*GroupConfig{"default": {}}
	cfg.Users = &UsersConfig{Inline: []*UserConfig{{Name: "alice", Group: "default", APIKey: "sk-alice", Limits: &LimitsConfig{}}}}
	h, err := New(context.Background(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), cfg, "llmgw")
	require.NoError(t, err)
	return h
}

const upstreamsSSE = "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: {\"choices\":[],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1}}\n\ndata: [DONE]\n\n"

func TestUpstreams_StreamingChat_TwoModelsTwoServers(t *testing.T) {
	rec := &upstreamRecorder{}
	base := httptest.NewServer(rec.handler("base", "text/event-stream", upstreamsSSE))
	defer base.Close()
	qwen := httptest.NewServer(rec.handler("qwen", "text/event-stream", upstreamsSSE))
	defer qwen.Close()
	embed := httptest.NewServer(rec.handler("embed", "application/json", `{"data":[],"usage":{"prompt_tokens":1}}`))
	defer embed.Close()

	h := newUpstreamsGateway(t, &ProviderConfig{
		Type: "openai", BaseURL: base.URL, APIKey: "sk-up", Models: []string{"current"},
		ModelBaseURLs: map[string]string{"Qwen3.8-27B": qwen.URL, "e5": embed.URL},
	})

	chat := func(model string) string {
		req := newUnifiedRequest(t, http.MethodPost, "/v1/chat/completions", "sk-alice",
			map[string]any{"model": model, "stream": true, "messages": []any{map[string]any{"role": "user", "content": "hi"}}})
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		return w.Body.String()
	}
	assert.Contains(t, chat("gx10/Qwen3.8-27B"), "[DONE]")
	assert.Contains(t, chat("gx10/current"), "[DONE]")

	req := newUnifiedRequest(t, http.MethodPost, "/v1/embeddings", "sk-alice", map[string]any{"model": "gx10/e5", "input": "x"})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	assert.Equal(t, []upstreamHit{
		{"qwen", "/v1/chat/completions", "Bearer sk-up", "Qwen3.8-27B"},
		{"base", "/v1/chat/completions", "Bearer sk-up", "current"},
		{"embed", "/v1/embeddings", "Bearer sk-up", "e5"},
	}, rec.snapshot())

	// ModelBaseURLs ids are declared models: they appear in /v1/models.
	mreq := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	mreq.Header.Set("Authorization", "Bearer sk-alice")
	mw := httptest.NewRecorder()
	h.ServeHTTP(mw, mreq)
	require.Equal(t, http.StatusOK, mw.Code)
	assert.Contains(t, mw.Body.String(), `"id":"Qwen3.8-27B"`)
	assert.Contains(t, mw.Body.String(), `"id":"e5"`)
}

func TestUpstreams_Passthrough_ModelAndPath(t *testing.T) {
	rec := &upstreamRecorder{}
	base := httptest.NewServer(rec.handler("base", "application/json", `{}`))
	defer base.Close()
	rr := httptest.NewServer(rec.handler("rerank", "application/json", `{}`))
	defer rr.Close()
	thx := httptest.NewServer(rec.handler("thx", "application/json", `{}`))
	defer thx.Close()

	h := newUpstreamsGateway(t, &ProviderConfig{
		Type: "openai", BaseURL: base.URL, Models: []string{"current"},
		ModelBaseURLs: map[string]string{"bge": rr.URL},
		PathBaseURLs:  map[string]string{"/v1/decide": thx.URL},
	})
	post := func(path, body string) {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer sk-alice")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	}
	post("/gx10/v1/rerank", `{"model":"gx10/bge","query":"q"}`)
	post("/gx10/v1/rerank", `{"model":"bge","query":"q"}`)
	post("/gx10/v1/decide", `{"x":1}`)
	post("/gx10/v1/decide/batch", `{"x":1}`)
	post("/gx10/v1/other", `{"model":"current"}`)

	var servers, paths []string
	for _, hit := range rec.snapshot() {
		servers = append(servers, hit.server)
		paths = append(paths, hit.path)
	}
	assert.Equal(t, []string{"rerank", "rerank", "thx", "thx", "base"}, servers)
	assert.Equal(t, []string{"/v1/rerank", "/v1/rerank", "/v1/decide", "/v1/decide/batch", "/v1/other"}, paths)
}

func TestUpstreams_Passthrough_PathOnly(t *testing.T) {
	rec := &upstreamRecorder{}
	base := httptest.NewServer(rec.handler("base", "application/json", `{}`))
	defer base.Close()
	thx := httptest.NewServer(rec.handler("thx", "application/json", `{}`))
	defer thx.Close()

	h := newUpstreamsGateway(t, &ProviderConfig{
		Type: "openai", BaseURL: base.URL, Models: []string{"current"},
		PathBaseURLs: map[string]string{"/v1/decide": thx.URL},
	})
	post := func(path, body string) {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer sk-alice")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	}
	post("/gx10/v1/decide", `{"model":"current"}`)
	post("/gx10/v1/other", `{"model":"current"}`)

	var servers []string
	for _, hit := range rec.snapshot() {
		servers = append(servers, hit.server)
	}
	assert.Equal(t, []string{"thx", "base"}, servers)
}

type failingBody struct{ read bool }

func (f *failingBody) Read(p []byte) (int, error) {
	if !f.read {
		f.read = true
		return copy(p, `{"mod`), nil
	}
	return 0, io.ErrClosedPipe
}

func TestUpstreams_Passthrough_BodyReadError_400(t *testing.T) {
	rec := &upstreamRecorder{}
	base := httptest.NewServer(rec.handler("base", "application/json", `{}`))
	defer base.Close()
	h := newUpstreamsGateway(t, &ProviderConfig{
		Type: "openai", BaseURL: base.URL, Models: []string{"current"},
		ModelBaseURLs: map[string]string{"bge": base.URL},
	})
	req := httptest.NewRequest(http.MethodPost, "/gx10/v1/rerank", &failingBody{})
	req.Header.Set("Authorization", "Bearer sk-alice")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	assert.Empty(t, rec.snapshot())
}

func TestUpstreams_NoNewFields_AllTrafficToBaseURL(t *testing.T) {
	rec := &upstreamRecorder{}
	base := httptest.NewServer(rec.handler("base", "application/json", `{"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	defer base.Close()
	h := newUpstreamsGateway(t, &ProviderConfig{Type: "openai", BaseURL: base.URL, Models: []string{"current"}})

	req := newUnifiedRequest(t, http.MethodPost, "/v1/chat/completions", "sk-alice",
		map[string]any{"model": "gx10/current", "messages": []any{map[string]any{"role": "user", "content": "hi"}}})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	preq := httptest.NewRequest(http.MethodPost, "/gx10/v1/decide", strings.NewReader(`{"model":"current"}`))
	preq.Header.Set("Authorization", "Bearer sk-alice")
	preq.Header.Set("Content-Type", "application/json")
	pw := httptest.NewRecorder()
	h.ServeHTTP(pw, preq)
	require.Equal(t, http.StatusOK, pw.Code)

	hits := rec.snapshot()
	require.Len(t, hits, 2)
	assert.Equal(t, "base", hits[0].server)
	assert.Equal(t, "base", hits[1].server)
	assert.Equal(t, "/v1/decide", hits[1].path)
}

func modelsServer(t *testing.T, body string, hits *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits != nil {
			hits.Add(1)
		}
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestOpenAIAdapter_ModelBaseURLs_DiscoveryAndMetadataQueryEveryUpstream(t *testing.T) {
	t.Parallel()
	var hitsA, hitsB atomic.Int32
	// Upstream B also lists "only-on-main", which is routed to baseURL, so
	// B's claim on it must be ignored.
	a := modelsServer(t, `{"data":[{"id":"main-model","max_model_len":1000},{"id":"only-on-main","max_model_len":2000}]}`, &hitsA)
	b := modelsServer(t, `{"data":[{"id":"glm","max_model_len":524288},{"id":"qwen","max_model_len":262144,"loaded_context_length":100000},{"id":"only-on-main","max_model_len":999}]}`, &hitsB)

	ad := newOpenAIAdapter("d1", a.URL, "")
	ad.modelBases = map[string]string{"glm": b.URL, "qwen": b.URL}
	ad.metadataPath = "/v1/models"

	ids, err := ad.listModels(context.Background())
	require.NoError(t, err)
	assert.Equal(t, []string{"main-model", "only-on-main", "glm", "qwen"}, ids)

	got, err := ad.fetchModelMetadata(context.Background())
	require.NoError(t, err)
	assert.Equal(t, map[string]int{
		"main-model":   1000,
		"only-on-main": 2000,
		"glm":          524288,
		"qwen":         100000,
	}, got)
	assert.EqualValues(t, 2, hitsA.Load(), "baseURL queried once per call")
	assert.EqualValues(t, 2, hitsB.Load(), "shared modelBaseUrls upstream queried once per call, not once per model")
}

func statusServer(t *testing.T, code int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(code)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestOpenAIAdapter_ModelBaseURLs_FailingUpstream(t *testing.T) {
	t.Parallel()
	good := modelsServer(t, `{"data":[{"id":"main-model","max_model_len":1000}]}`, nil)
	bad := statusServer(t, http.StatusInternalServerError)

	ad := newOpenAIAdapter("d1", good.URL, "")
	ad.modelBases = map[string]string{"glm": bad.URL}
	ad.metadataPath = "/v1/models"

	ids, err := ad.listModels(context.Background())
	require.NoError(t, err, "a failing modelBaseUrls upstream must not fail discovery")
	assert.Equal(t, []string{"main-model"}, ids)
	errs := ad.upstreamErrors()
	require.Len(t, errs, 1)
	assert.Equal(t, bad.URL, errs[0].Upstream)

	got, err := ad.fetchModelMetadata(context.Background())
	require.NoError(t, err)
	assert.Equal(t, map[string]int{"main-model": 1000}, got, "metadata keeps the healthy upstream's ids")
}

func TestOpenAIAdapter_BaseURLFailure_FailsDiscovery(t *testing.T) {
	t.Parallel()
	good := modelsServer(t, `{"data":[{"id":"glm"}]}`, nil)
	bad := statusServer(t, http.StatusBadGateway)

	ad := newOpenAIAdapter("d1", bad.URL, "")
	ad.modelBases = map[string]string{"glm": good.URL}

	_, err := ad.listModels(context.Background())
	assert.Error(t, err)
	assert.Empty(t, ad.upstreamErrors())
}

// Mirrors uni on d1: a TEI upstream answering 404 and a scaled-to-zero
// reranker answering 502 must not degrade the provider.
func TestGateway_ModelBaseURLsFailures_ProviderStaysHealthy(t *testing.T) {
	t.Parallel()
	main := modelsServer(t, `{"data":[{"id":"main-model"}]}`, nil)
	other := modelsServer(t, `{"data":[{"id":"glm"},{"id":"main-model"}]}`, nil)
	tei := statusServer(t, http.StatusNotFound)
	rerank := statusServer(t, http.StatusBadGateway)

	cfg := newAdminTestConfig()
	cfg.Providers = map[string]*ProviderConfig{
		"uni": {
			Type: "openai", BaseURL: main.URL, APIKey: "sk", Discovery: true,
			Models: []string{"e5-tei", "reranker"},
			ModelBaseURLs: map[string]string{
				"glm": other.URL, "e5-tei": tei.URL, "reranker": rerank.URL,
			},
		},
	}
	h, _ := newAdminGatewayHandle(t, cfg)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, adminRequest(http.MethodGet, adminOverviewPath, "sk-admin1"))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var got adminOverviewResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	require.Len(t, got.Providers, 1)
	p := got.Providers[0]

	assert.Empty(t, p.LastErr)
	assert.Equal(t, "closed", p.HealthState)
	assert.Equal(t, []string{"e5-tei", "glm", "main-model", "reranker"}, p.Models)

	require.Len(t, p.UpstreamErrors, 2)
	byUp := map[string]string{}
	for _, e := range p.UpstreamErrors {
		byUp[e.Upstream] = e.Error
	}
	assert.Contains(t, byUp[tei.URL], "404")
	assert.Contains(t, byUp[rerank.URL], "502")
	assert.Contains(t, rec.Body.String(), `"upstreamErrors"`)
}

func TestGateway_BaseURLFailure_ProviderDegradedAsBefore(t *testing.T) {
	t.Parallel()
	bad := statusServer(t, http.StatusNotFound)
	good := modelsServer(t, `{"data":[{"id":"glm"}]}`, nil)

	cfg := newAdminTestConfig()
	cfg.Providers = map[string]*ProviderConfig{
		"uni": {
			Type: "openai", BaseURL: bad.URL, APIKey: "sk", Discovery: true,
			Models:        []string{"glm"},
			ModelBaseURLs: map[string]string{"glm": good.URL},
		},
	}
	h, _ := newAdminGatewayHandle(t, cfg)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, adminRequest(http.MethodGet, adminOverviewPath, "sk-admin1"))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var got adminOverviewResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	require.Len(t, got.Providers, 1)
	assert.Contains(t, got.Providers[0].LastErr, "404")
	assert.Empty(t, got.Providers[0].UpstreamErrors)
}

func hangingServer(t *testing.T) *httptest.Server {
	t.Helper()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	return srv
}

func hangingUpstreamAdapter(t *testing.T) (*openaiAdapter, string) {
	t.Helper()
	main := modelsServer(t, `{"data":[{"id":"main-model","max_model_len":1000}]}`, nil)
	other := modelsServer(t, `{"data":[{"id":"glm","max_model_len":2000}]}`, nil)
	hang := hangingServer(t)
	ad := newOpenAIAdapter("gx10", main.URL, "")
	ad.modelBases = map[string]string{"glm": other.URL, "rerank": hang.URL}
	ad.metadataPath = "/v1/models"
	return ad, hang.URL
}

func TestOpenAIAdapter_HangingModelBaseURL_DoesNotUseUpSharedDeadline(t *testing.T) {
	t.Parallel()
	ad, hangURL := hangingUpstreamAdapter(t)

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	start := time.Now()
	ids, err := ad.listModels(ctx)
	elapsed := time.Since(start)

	require.NoError(t, err, "a hanging modelBaseUrls upstream must not fail discovery")
	assert.Equal(t, []string{"main-model", "glm"}, ids)
	assert.Less(t, elapsed, 3500*time.Millisecond, "child timeout leaves headroom inside the parent deadline")
	require.Len(t, ad.upstreamErrors(), 1)
	failure := ad.upstreamErrors()[0]
	assert.Equal(t, hangURL, failure.Upstream)
	assert.Contains(t, failure.Err, "context deadline exceeded")
}

func TestOpenAIAdapter_HangingModelBaseURL_MetadataKeepsOthers(t *testing.T) {
	t.Parallel()
	ad, _ := hangingUpstreamAdapter(t)

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	start := time.Now()
	got, err := ad.fetchModelMetadata(ctx)
	elapsed := time.Since(start)

	require.NoError(t, err)
	assert.Equal(t, map[string]int{"main-model": 1000, "glm": 2000}, got)
	assert.Less(t, elapsed, 3500*time.Millisecond)
}

func TestOpenAIAdapter_HangingBaseURL_FailsDiscovery(t *testing.T) {
	t.Parallel()
	good := modelsServer(t, `{"data":[{"id":"glm"}]}`, nil)
	ad := newOpenAIAdapter("gx10", hangingServer(t).URL, "")
	ad.modelBases = map[string]string{"glm": good.URL}

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	_, err := ad.listModels(ctx)
	require.Error(t, err)
	assert.Empty(t, ad.upstreamErrors())
}

func TestOpenAIAdapter_ParentCancel_FailsDiscovery(t *testing.T) {
	t.Parallel()
	ad, _ := hangingUpstreamAdapter(t)

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(200*time.Millisecond, cancel)
	_, err := ad.listModels(ctx)
	require.Error(t, err)
	assert.Empty(t, ad.upstreamErrors())
}
