package traefikllmgateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func boundGateway(t *testing.T, cfg *Config) http.Handler {
	t.Helper()
	h, err := New(context.Background(), http.NotFoundHandler(), cfg, "x")
	require.NoError(t, err)
	return h
}

func TestAnonymousOrigin_V1AndPassthrough(t *testing.T) {
	t.Parallel()
	up := newPathModelUpstream(t, nil)
	cfg := CreateConfig()
	cfg.Providers = map[string]*ProviderConfig{"o": {Type: "openai", BaseURL: up.srv.URL, APIKey: "k", Models: []string{"m"}}}
	cfg.Groups = map[string]*GroupConfig{"public": {}}
	cfg.Users = &UsersConfig{
		AnonymousGroup: "public", AnonymousAcceptAnyKey: true,
		Inline: []*UserConfig{{Name: "u", APIKey: "key", Group: "public"}},
	}
	h := boundGateway(t, cfg)
	do := func(method, path, auth string, header http.Header) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(`{"model":"o/m","messages":[{"role":"user","content":"hi"}],"input":"hi","query":"q","documents":["d"],"prompt":"p"}`))
		r.Header.Set("Content-Type", "application/json")
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		for name, values := range header {
			r.Header[name] = values
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	evil := http.Header{"Origin": {"https://evil.example"}}
	routes := []struct{ method, path string }{
		{http.MethodGet, "/v1/models"},
		{http.MethodGet, "/v1/mcp/servers"},
		{http.MethodGet, "/v1/agents"},
		{http.MethodPost, "/v1/chat/completions"},
		{http.MethodPost, "/v1/embeddings"},
		{http.MethodPost, "/v1/rerank"},
		{http.MethodPost, "/v1/messages"},
		{http.MethodPost, "/v1/messages/count_tokens"},
		{http.MethodPost, "/v1/images/generations"},
		{http.MethodPost, "/v1/audio/speech"},
		{http.MethodPost, "/v1/audio/transcriptions"},
		{http.MethodPost, "/o/v1/chat/completions"},
		{http.MethodGet, "/o/v1/models"},
		{http.MethodOptions, "/o/v1/chat/completions"},
	}
	for _, rt := range routes {
		assert.Equal(t, 403, do(rt.method, rt.path, "", evil).Code, rt.path)
		assert.Equal(t, 403, do(rt.method, rt.path, "Bearer placeholder", evil).Code, rt.path)
		assert.NotEqual(t, 403, do(rt.method, rt.path, "", nil).Code, rt.path)
		assert.NotEqual(t, 403, do(rt.method, rt.path, "Bearer key", evil).Code, rt.path)
	}
	assert.Contains(t, do(http.MethodPost, "/v1/messages", "", evil).Body.String(), `"type":"error"`)
	preflight := http.Header{"Origin": {"https://app.example"}, "Access-Control-Request-Method": {"POST"}}
	assert.Equal(t, 200, do(http.MethodOptions, "/o/v1/chat/completions", "", preflight).Code, "a keyed browser app keeps its preflight")
}
