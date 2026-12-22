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

func TestAnonymousOrigin_MCPAndA2A(t *testing.T) {
	t.Parallel()
	up := newPathModelUpstream(t, nil)
	cfg := CreateConfig()
	cfg.Providers = map[string]*ProviderConfig{"o": {Type: "openai", BaseURL: up.srv.URL, APIKey: "k", Models: []string{"m"}}}
	cfg.MCPServers = map[string]*TargetConfig{"tools": {URL: up.srv.URL}}
	cfg.Agents = map[string]*AgentConfig{"bot": {URL: up.srv.URL}}
	cfg.Groups = map[string]*GroupConfig{"public": {}}
	cfg.Users = &UsersConfig{
		AnonymousGroup: "public", AnonymousAcceptAnyKey: true,
		Inline: []*UserConfig{{Name: "u", APIKey: "key", Group: "public"}},
	}
	h, err := New(context.Background(), http.NotFoundHandler(), cfg, "x")
	require.NoError(t, err)
	do := func(path, auth string, origin []string) int {
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		if origin != nil {
			r.Header["Origin"] = origin
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	for _, path := range []string{"/mcp", "/mcp/tools/x", "/a2a/bot/x"} {
		assert.Equal(t, 403, do(path, "", []string{"https://evil.example"}), path)
		assert.Equal(t, 403, do(path, "Bearer placeholder", []string{"null"}), path)
		assert.Equal(t, 403, do(path, "", []string{""}), path)
		assert.Equal(t, 200, do(path, "", nil), path)
		assert.Equal(t, 200, do(path, "Bearer key", []string{"https://app.example"}), path)
	}
}
