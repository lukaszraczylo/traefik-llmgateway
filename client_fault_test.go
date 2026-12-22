package traefikllmgateway

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// zeroReader yields n zero bytes with no declared length, as a chunked upload does.
type zeroReader struct{ n int64 }

func (z *zeroReader) Read(p []byte) (int, error) {
	if z.n <= 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > z.n {
		p = p[:z.n]
	}
	z.n -= int64(len(p))
	return len(p), nil
}

func TestTargetHealth_ClientFaultsRecordNothing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	t.Cleanup(srv.Close)
	cfg := CreateConfig()
	cfg.Providers = map[string]*ProviderConfig{"openai": {Type: providerTypeOpenAI, BaseURL: srv.URL, APIKey: "k"}}
	cfg.MCPServers = map[string]*TargetConfig{"tools": {URL: srv.URL}}
	cfg.Groups = map[string]*GroupConfig{"default": {}}
	cfg.Users = &UsersConfig{Inline: []*UserConfig{{Name: "a", Group: "default", APIKey: "sk-a"}}}
	h, gw := newAdminGatewayHandle(t, cfg)

	request := func(body io.Reader, length int64) *http.Request {
		req := httptest.NewRequest(http.MethodPost, "/mcp/tools/rpc", body)
		req.ContentLength = length
		req.Header.Set("Authorization", "Bearer sk-a")
		return req
	}
	cases := map[string]func(){
		"declared length over the cap": func() {
			h.ServeHTTP(httptest.NewRecorder(), request(strings.NewReader("x"), maxPassthroughBytes+1))
		},
		"chunked body over the cap": func() {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, request(&zeroReader{n: maxPassthroughBytes + 2}, -1))
			assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
		},
		"client write error": func() {
			h.ServeHTTP(brokenPipeWriter{newRecordingWriter()}, request(strings.NewReader("{}"), 2))
		},
	}
	for name, run := range cases {
		t.Run(name, func(t *testing.T) {
			run()
			snap := gw.targetHealth.snapshot(targetKindMCP, "tools")
			assert.False(t, snap.observed, "recorded %q", snap.lastError)
		})
	}
}
