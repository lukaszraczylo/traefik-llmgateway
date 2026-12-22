package traefikllmgateway

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	gemKey     = "gw-live-MARKER"
	gemExpired = "gw-old-MARKER"
	gemPath    = "/g/v1beta/models/m:generateContent"
	oaiPath    = "/o/v1/chat/completions"
)

func geminiKeyGateway(t *testing.T, mutate func(*Config), sent *[]*http.Request) http.Handler {
	t.Helper()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*sent = append(*sent, r.Clone(context.Background()))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(up.Close)
	cfg := CreateConfig()
	cfg.Providers = map[string]*ProviderConfig{
		"g": {Type: "gemini", BaseURL: up.URL, APIKey: "provider-key", Models: []string{"m"}},
		"o": {Type: "openai", BaseURL: up.URL, APIKey: "provider-key", Models: []string{"m"}},
	}
	cfg.Groups = map[string]*GroupConfig{"eng": {}, "public": {}}
	cfg.Users = &UsersConfig{Inline: []*UserConfig{{
		Name: "u", Group: "eng", APIKey: gemKey,
		APIKeys: []*APIKeyConfig{{Key: gemExpired, ExpiresAt: "2000-01-01T00:00:00Z"}},
	}}}
	if mutate != nil {
		mutate(cfg)
	}
	h, err := New(context.Background(), http.NotFoundHandler(), cfg, "x")
	require.NoError(t, err)
	return h
}

func TestGeminiKey(t *testing.T) {
	anon := func(anyKey bool) func(*Config) {
		return func(c *Config) { c.Users.AnonymousGroup, c.Users.AnonymousAcceptAnyKey = "public", anyKey }
	}
	off := func(c *Config) { f := false; c.GeminiKeyHeaders = &f }
	bearer := func(k string) http.Header { return http.Header{"Authorization": {"Bearer " + k}} }
	goog := func(k string) http.Header { return http.Header{"X-Goog-Api-Key": {k}} }
	both := func(a, b http.Header) http.Header {
		for k, v := range b {
			a[k] = v
		}
		return a
	}
	cases := []struct {
		header    http.Header
		config    func(*Config)
		name      string
		target    string
		wantQuery string
		wantGoog  string
		want      int
	}{
		{name: "header", target: gemPath, header: goog(gemKey), want: 200, wantGoog: "provider-key"},
		{name: "query", target: gemPath + "?alt=sse&key=" + gemKey + "&a=%2F", want: 200, wantQuery: "alt=sse&a=%2F", wantGoog: "provider-key"},
		{name: "encoded name", target: gemPath + "?%6bey=" + gemKey, want: 200, wantGoog: "provider-key"},
		{name: "semicolon", target: gemPath + "?a=1;key=" + gemKey, want: 200, wantGoog: "provider-key"},
		{name: "other header wins", target: gemPath + "?key=nope-MARKER", header: both(bearer(gemKey), goog("nope-MARKER")), want: 200, wantGoog: "provider-key"},
		{name: "wrong other header wins", target: gemPath, header: both(bearer("nope-MARKER"), goog(gemKey)), want: 401},
		{name: "header beats query", target: gemPath + "?key=" + gemKey, header: goog("nope-MARKER"), want: 401},
		{name: "unknown", target: gemPath + "?key=nope-MARKER", want: 401},
		{name: "unknown with anonymousGroup", target: gemPath, header: goog("nope-MARKER"), config: anon(false), want: 401},
		{name: "unknown with anyKey", target: gemPath + "?key=nope-MARKER", config: anon(true), want: 200, wantGoog: "provider-key"},
		{name: "expired header", target: gemPath, header: goog(gemExpired), want: 401},
		{name: "expired query with anyKey", target: gemPath + "?key=" + gemExpired, config: anon(true), want: 401},
		{name: "expired header off gemini with anyKey", target: oaiPath, header: goog(gemExpired), config: anon(true), want: 401},
		{name: "header off gemini", target: oaiPath, header: goog(gemKey), want: 200},
		{name: "query off gemini is no credential", target: oaiPath + "?key=" + gemKey, want: 401},
		{name: "gateway key in query off gemini is removed", target: oaiPath + "?key=" + gemKey + "&b=2", header: bearer(gemKey), want: 200, wantQuery: "b=2"},
		{name: "own query value off gemini stays", target: oaiPath + "?key=theirs", header: bearer(gemKey), want: 200, wantQuery: "key=theirs"},
		{name: "own header off gemini stays", target: oaiPath, header: both(bearer(gemKey), goog("theirs")), want: 200, wantGoog: "theirs"},
		{name: "own header off gemini is no credential", target: oaiPath, header: goog("theirs"), config: anon(false), want: 200, wantGoog: "theirs"},
		{name: "off: header", target: gemPath, header: goog(gemKey), config: off, want: 401},
		{name: "off: query", target: gemPath + "?key=" + gemKey, config: off, want: 401},
		{name: "off: forwarded", target: oaiPath + "?key=theirs", header: both(bearer(gemKey), goog("theirs")), config: off, want: 200, wantQuery: "key=theirs", wantGoog: "theirs"},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			var sent []*http.Request
			stderr := captureStderrStart()
			h := geminiKeyGateway(t, tt.config, &sent)
			r := httptest.NewRequest(http.MethodPost, tt.target, strings.NewReader(`{"model":"m"}`))
			for k, v := range tt.header {
				r.Header[k] = v
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			out := captureStderrStop(stderr) + w.Body.String()

			require.Equal(t, tt.want, w.Code, w.Body.String())
			assert.NotContains(t, out, "MARKER")
			if tt.want != 200 {
				assert.Empty(t, sent)
				return
			}
			require.Len(t, sent, 1)
			assert.Equal(t, tt.wantQuery, sent[0].URL.RawQuery)
			assert.Equal(t, tt.wantGoog, sent[0].Header.Get("X-Goog-Api-Key"))
			assert.NotContains(t, fmt.Sprint(sent[0].URL, sent[0].Header), "MARKER")
		})
	}
}
