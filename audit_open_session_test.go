package traefikllmgateway

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sessionUpstream records what reaches the MCP server.
type sessionUpstream struct {
	srv      *httptest.Server
	endpoint string
	headers  []string
	queries  []string
	mu       sync.Mutex
}

func newSessionUpstream(t *testing.T) *sessionUpstream {
	t.Helper()
	up := &sessionUpstream{}
	up.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		up.mu.Lock()
		up.headers = append(up.headers, r.Header.Get(mcpSessionHeader))
		up.queries = append(up.queries, r.URL.RawQuery)
		endpoint := up.endpoint
		up.mu.Unlock()
		if r.Method == http.MethodGet && endpoint != "" {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, ": hello\r\n\r\nevent: endpoint\r\ndata: "+endpoint+"\r\n\r\nevent: message\r\ndata: /m?sessionId=later\r\n\r\n")
			return
		}
		w.Header().Set(mcpSessionHeader, "up.sess-1")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{}}`))
	}))
	t.Cleanup(up.srv.Close)
	return up
}

func (u *sessionUpstream) last() (header, query string, hits int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.headers) == 0 {
		return "", "", 0
	}
	return u.headers[len(u.headers)-1], u.queries[len(u.queries)-1], len(u.headers)
}

func sessionConfig(url string, serverHeaders map[string]string) *Config {
	cfg := CreateConfig()
	cfg.Providers = map[string]*ProviderConfig{"o": {Type: "openai", BaseURL: url, APIKey: "provider-secret-key", Models: []string{"m"}}}
	cfg.MCPServers = map[string]*TargetConfig{
		"a": {URL: url, Headers: serverHeaders},
		"b": {URL: url, Headers: serverHeaders},
	}
	cfg.Groups = map[string]*GroupConfig{"g": {}}
	cfg.Users = &UsersConfig{Inline: []*UserConfig{
		{Name: "alice", APIKey: "alice-key", Group: "g"},
		{Name: "bob", APIKey: "bob-key", Group: "g"},
	}}
	return cfg
}

func boundGateway(t *testing.T, cfg *Config) http.Handler {
	t.Helper()
	h, err := New(context.Background(), http.NotFoundHandler(), cfg, "x")
	require.NoError(t, err)
	return h
}

func sessionDo(h http.Handler, method, path, key string, header http.Header) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	r.Header.Set("Authorization", "Bearer "+key)
	for name, values := range header {
		r.Header[name] = values
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func sessionHeader(values ...string) http.Header {
	return http.Header{mcpSessionHeader: values}
}

func TestMCPSessionBoundToUserAndServer(t *testing.T) {
	t.Parallel()
	for _, headers := range []map[string]string{nil, {"Authorization": "Bearer server-secret-value"}} {
		up := newSessionUpstream(t)
		h := boundGateway(t, sessionConfig(up.srv.URL, headers))
		first := sessionDo(h, http.MethodPost, "/mcp/a", "alice-key", nil)
		require.Equal(t, 200, first.Code, first.Body.String())
		signed := first.Header().Get(mcpSessionHeader)
		require.True(t, strings.HasPrefix(signed, "up.sess-1."), signed)

		// A second replica with the same config accepts the id.
		replica := boundGateway(t, sessionConfig(up.srv.URL, headers))
		for _, method := range []string{http.MethodPost, http.MethodGet, http.MethodDelete} {
			w := sessionDo(replica, method, "/mcp/a", "alice-key", sessionHeader(signed))
			assert.Equal(t, 200, w.Code, method)
			got, _, _ := up.last()
			assert.Equal(t, "up.sess-1", got, method)
			assert.Equal(t, signed, w.Header().Get(mcpSessionHeader), method)
		}

		_, _, before := up.last()
		refused := map[string]struct {
			header    http.Header
			path, key string
		}{
			"other user":   {sessionHeader(signed), "/mcp/a", "bob-key"},
			"other server": {sessionHeader(signed), "/mcp/b", "alice-key"},
			"unsigned":     {sessionHeader("up.sess-1"), "/mcp/a", "alice-key"},
			"no dot":       {sessionHeader("abc"), "/mcp/a", "alice-key"},
			"empty":        {sessionHeader(""), "/mcp/a", "alice-key"},
			"tampered":     {sessionHeader("up.sess-2" + signed[len("up.sess-1"):]), "/mcp/a", "alice-key"},
			"two values":   {sessionHeader(signed, "up.sess-1"), "/mcp/a", "alice-key"},
		}
		for name, tc := range refused {
			for _, method := range []string{http.MethodPost, http.MethodGet, http.MethodDelete} {
				w := sessionDo(h, method, tc.path, tc.key, tc.header)
				assert.Equal(t, 404, w.Code, "%s %s", name, method)
			}
		}
		_, _, after := up.last()
		assert.Equal(t, before, after, "a refused id must not reach the server")

		w := sessionDo(h, http.MethodPost, "/mcp/a", "bob-key", http.Header{"Mcp_session_id": {"up.sess-1"}})
		require.Equal(t, 200, w.Code)
		up.mu.Lock()
		assert.Empty(t, up.headers[len(up.headers)-1])
		up.mu.Unlock()
	}
}

func TestMCPSessionKeySources(t *testing.T) {
	t.Parallel()
	base := func() *Config { return sessionConfig("http://u:1", nil) }
	key := func(c *Config) string {
		k, err := deriveMCPSessionKey(c)
		require.NoError(t, err)
		return string(k)
	}
	assert.Equal(t, key(base()), key(base()))
	rotated := base()
	rotated.Providers["o"].APIKey = "another-secret"
	assert.NotEqual(t, key(base()), key(rotated))
	header := base()
	header.MCPServers["a"].Headers = map[string]string{"X-Key": "header-secret"}
	assert.NotEqual(t, key(base()), key(header))
	none := base()
	none.Providers["o"].APIKey = ""
	assert.Empty(t, key(none))
	none.MCPServers["a"].Headers = map[string]string{"Accept": "application/json"}
	assert.Empty(t, key(none), "protocol text is not a secret")
	none.MCPServers["a"].URL = "http://user:pw@u:1"
	assert.NotEmpty(t, key(none))
}

// With no configured secret there is nothing to sign with, so ids pass unchanged.
func TestMCPSessionWithoutSecretPassesThrough(t *testing.T) {
	t.Parallel()
	up := newSessionUpstream(t)
	cfg := sessionConfig(up.srv.URL, nil)
	cfg.Providers["o"].APIKey = ""
	h := boundGateway(t, cfg)
	w := sessionDo(h, http.MethodPost, "/mcp/a?sessionId=raw", "alice-key", sessionHeader("raw-id"))
	require.Equal(t, 200, w.Code, w.Body.String())
	assert.Equal(t, "up.sess-1", w.Header().Get(mcpSessionHeader))
	header, query, _ := up.last()
	assert.Equal(t, "raw-id", header)
	assert.Equal(t, "sessionId=raw", query)
}

func TestMCPLegacySSESessionBound(t *testing.T) {
	t.Parallel()
	for _, headers := range []map[string]string{nil, {"Authorization": "Bearer server-secret-value"}} {
		for _, param := range []string{"sessionId", "session_id"} {
			up := newSessionUpstream(t)
			up.endpoint = "/messages?x=1&" + param + "=abc123&y=2"
			h := boundGateway(t, sessionConfig(up.srv.URL, headers))
			stream := sessionDo(h, http.MethodGet, "/mcp/a/sse", "alice-key", nil)
			require.Equal(t, 200, stream.Code)
			body := stream.Body.String()
			_, rest, ok := strings.Cut(body, "data: /messages?x=1&")
			require.True(t, ok, body)
			pair, _, ok := strings.Cut(rest, "&y=2\r\n")
			require.True(t, ok, body)
			require.True(t, strings.HasPrefix(pair, param+"=abc123."), pair)
			assert.Contains(t, body, ": hello\r\n\r\n")
			assert.Contains(t, body, "data: /m?sessionId=later\r\n", "only the endpoint event is rewritten")

			w := sessionDo(h, http.MethodPost, "/mcp/a/messages?x=1&"+pair, "alice-key", nil)
			require.Equal(t, 200, w.Code, w.Body.String())
			_, query, before := up.last()
			assert.Equal(t, "x=1&"+param+"=abc123", query)

			for name, tc := range map[string]struct{ key, query string }{
				"other user":  {"bob-key", pair},
				"unsigned":    {"alice-key", param + "=abc123"},
				"upper case":  {"alice-key", strings.ToUpper(param) + "=abc123"},
				"escaped key": {"alice-key", "%73" + param[1:] + "=abc123"},
				"semicolon":   {"alice-key", "x=1;" + param + "=abc123"},
				"second":      {"alice-key", pair + "&" + param + "=abc123"},
				"bad escape":  {"alice-key", "%zz=1"},
			} {
				w := sessionDo(h, http.MethodPost, "/mcp/a/messages?"+tc.query, tc.key, nil)
				assert.Equal(t, 404, w.Code, name)
			}
			_, _, after := up.last()
			assert.Equal(t, before, after)
		}
	}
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
